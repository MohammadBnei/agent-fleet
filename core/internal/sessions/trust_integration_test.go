//go:build integration

package sessions

import (
	"context"
	"strings"
	"testing"

	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
)

// docs/adr/0086 §2: the set is stored at create, read by VerifyLease, kept by a re-warm, and only ever narrows.
func TestTrustSet_StoredAtCreateKeptByWarmAndOnlyNarrows(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)

	// No tier given: an owner or fleet trigger, BC.
	owner, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "dream-analyst"})
	if err != nil {
		t.Fatal(err)
	}
	// An untrusted trigger whose definition names B.
	set := TrustSetFor(TierUntrusted)
	insertDefinition(t, pool, "a", "sha-a", 1)
	id, err := store.Create(ctx, CreateParams{Repo: "dream-analyst", PermissionMode: "default", DefinitionName: "a", DefinitionSHA: "sha-a", TrustSet: set})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{owner: "BC", id: "AB"} {
		if got, err := store.Get(ctx, id); err != nil || got.TrustSet != want {
			t.Fatalf("Get = %+v, %v; want trust set %q", got, err, want)
		}
	}

	// Re-warm: a fresh lease each time, the same set, read by the auth lookup.
	for range 2 {
		lease, err := store.ReserveSlot(ctx, id, Caps{MaxLive: 5, MaxDefinition: 4})
		if err != nil {
			t.Fatal(err)
		}
		if ok, _, got, err := store.VerifyLease(ctx, id, lease); err != nil || !ok || got != "AB" {
			t.Fatalf("VerifyLease = %v %q %v, want the stored AB", ok, got, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE sessions SET pod_phase = 'Terminated' WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
	}

	// Narrowing is allowed, widening is not, and an unknown letter set is refused.
	if _, err := pool.Exec(ctx, `UPDATE sessions SET trust_set = 'AB' WHERE id = $1`, owner); err == nil || !strings.Contains(err.Error(), "only narrows") {
		t.Errorf("widening BC to AB: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET trust_set = 'ABC' WHERE id = $1`, id); err == nil || !strings.Contains(err.Error(), "only narrows") {
		t.Errorf("widening AB to ABC: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET trust_set = 'B' WHERE id = $1`, owner); err == nil {
		t.Error("a set outside the four was accepted")
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET trust_set = 'AB' WHERE id = $1`, id); err != nil {
		t.Errorf("same set: %v", err)
	}

	// A is a taint: dropping it is refused, dropping another letter is not.
	sup, err := store.Create(ctx, CreateParams{Repo: "dream-analyst", TrustSet: "ABC"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET trust_set = 'BC' WHERE id = $1`, sup); err == nil || !strings.Contains(err.Error(), "only narrows") {
		t.Errorf("dropping A (ABC to BC): %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET trust_set = 'AB' WHERE id = $1`, sup); err != nil {
		t.Errorf("ABC to AB: %v", err)
	}
}

// docs/adr/0091 §4: AB widens to BC or AC only inside a transaction that set fleet.trust_raise; nothing else widens.
func TestTrustSet_OnlyTheRaiseWidensAB(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)
	mk := func(set string) string {
		id, err := store.Create(ctx, CreateParams{Repo: "dream-analyst", TrustSet: set})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	raise := func(id, to string, flag bool) error {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if flag {
			if _, err := tx.Exec(ctx, `SELECT set_config('fleet.trust_raise', 'on', true)`); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE sessions SET trust_set = $2 WHERE id = $1`, id, to); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	ab := mk("AB")
	for _, to := range []string{"BC", "AC", "ABC"} {
		if err := raise(ab, to, false); err == nil || !strings.Contains(err.Error(), "only narrows") {
			t.Errorf("AB to %s without the flag: %v", to, err)
		}
	}
	if err := raise(ab, "ABC", true); err == nil {
		t.Error("AB to ABC with the flag was accepted")
	}
	if err := raise(mk("BC"), "ABC", true); err == nil {
		t.Error("BC to ABC with the flag was accepted")
	}
	if err := raise(mk("AC"), "ABC", true); err == nil {
		t.Error("AC to ABC with the flag was accepted")
	}
	if err := raise(mk("AB"), "BC", true); err == nil {
		t.Error("AB to BC with the flag was accepted")
	}
	id := mk("AB")
	if err := raise(id, "AC", true); err != nil {
		t.Errorf("AB to AC with the flag: %v", err)
	}
	// The flag was transaction-local: a later plain UPDATE is narrowing-only again.
	if _, err := pool.Exec(ctx, `UPDATE sessions SET trust_set = 'ABC' WHERE id = $1`, id); err == nil {
		t.Error("the flag leaked past its transaction")
	}
}
