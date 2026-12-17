//go:build integration

package sessions

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
)

// newRoleSession is a one-shot role session (docs/adr/0091 §1) on a repo.
func newRoleSession(t *testing.T, s *Store) string {
	t.Helper()
	id, err := s.Create(context.Background(), CreateParams{TrustSet: "BC", Repo: "dream-analyst", PermissionMode: "default",
		Role: "dev", AgentSpec: []byte("{}"), AgentSpecSHA: "sha-a"})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// newLegacyDefinitionSession is a row a retired definition left behind (the column stays, docs/adr/0091 step 12).
func newLegacyDefinitionSession(t *testing.T, pool *pgxpool.Pool, s *Store) string {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO agent_definitions (name, sha, spec, effective, valid) VALUES ('a', 'sha-a', '{}', '{}', true)`); err != nil {
		t.Fatal(err)
	}
	id, err := s.Create(context.Background(), CreateParams{TrustSet: "BC", Repo: "dream-analyst", PermissionMode: "default", DefinitionName: "a", DefinitionSHA: "sha-a"})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// newClientRoleSession is newRoleSession opened by a client: the only kind the agent pool bounds.
func newClientRoleSession(t *testing.T, s *Store) string {
	t.Helper()
	id, err := s.Create(context.Background(), CreateParams{TrustSet: "BC", Repo: "dream-analyst", PermissionMode: "default",
		Role: "dev", AgentSpec: []byte("{}"), AgentSpecSHA: "sha-a", Owner: "client:bridge", Invoker: "bridge"})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// A refused reservation must leave no trace: no lease, no phase.
func assertUntouched(t *testing.T, pool *pgxpool.Pool, id string) {
	t.Helper()
	var lease, phase *string
	if err := pool.QueryRow(context.Background(), `SELECT lease_id::text, pod_phase FROM sessions WHERE id = $1`, id).Scan(&lease, &phase); err != nil {
		t.Fatal(err)
	}
	if lease != nil || phase != nil {
		t.Fatalf("a refused reservation wrote lease=%v phase=%v", lease, phase)
	}
}

// A session still pinned to a retired definition never reserves a slot, and leaves no trace.
func TestReserveSlot_LegacyDefinitionRowIsRefused(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)
	id := newLegacyDefinitionSession(t, pool, store)
	if _, err := store.ReserveSlot(ctx, id, Caps{MaxLive: 5, MaxAgent: 2}); !errors.Is(err, ErrDefinitionInvalid) {
		t.Fatalf("got %v", err)
	}
	assertUntouched(t, pool, id)
}

// A role session draws on the agent pool, which sits inside MaxLive: a repo session keeps the rest.
func TestReserveSlot_AgentPool(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)
	caps := Caps{MaxLive: 5, MaxAgent: 1, MaxExternal: 5}

	if _, err := store.ReserveSlot(ctx, newClientRoleSession(t, store), caps); err != nil {
		t.Fatal(err)
	}
	second := newClientRoleSession(t, store)
	_, err := store.ReserveSlot(ctx, second, caps)
	if !errors.Is(err, ErrAtCapacity) || !strings.Contains(err.Error(), "agent pool full") {
		t.Fatalf("want the pool refusal, got %v", err)
	}
	assertUntouched(t, pool, second)
	if _, err := store.ReserveSlot(ctx, newSession(t, ctx, store), caps); err != nil {
		t.Fatalf("a repo session must still reserve with the pool full: %v", err)
	}
}

// Standing rows count only in the standing pool (docs/adr/0084 §9): a full MaxLive and a full agent pool do not
// refuse a character, and a character fills neither.
func TestReserveSlot_StandingPoolIsOutsideTheCap(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)
	caps := Caps{MaxLive: 2, MaxAgent: 0, MaxStanding: 1}
	char := func(name string) string {
		id, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "r", PermissionMode: "default", Role: "dev", AgentSpec: []byte("{}"), AgentSpecSHA: "sha-" + name,
			Character: name, Owner: "client:standing:" + name, Visibility: "private", Lifecycle: Standing, Invoker: "standing:" + name, ThreadKey: "main", StartedBy: "root"})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	if _, err := store.ReserveSlot(ctx, newSession(t, ctx, store), caps); err != nil {
		t.Fatal(err)
	}
	first := char("a")
	if _, err := store.ReserveSlot(ctx, first, caps); err != nil {
		t.Fatalf("a character draws on the standing pool, not MaxLive: %v", err)
	}
	second := char("b")
	if _, err := store.ReserveSlot(ctx, second, caps); !errors.Is(err, ErrAtCapacity) || !strings.Contains(err.Error(), "standing pool full (1/1)") {
		t.Fatalf("want the standing pool refusal, got %v", err)
	}
	assertUntouched(t, pool, second)
	// The character is in no other count: it leaves a second repo slot, and the third is refused by MaxLive alone.
	if _, err := store.ReserveSlot(ctx, newSession(t, ctx, store), caps); err != nil {
		t.Fatalf("a live character must not fill MaxLive: %v", err)
	}
	if _, err := store.ReserveSlot(ctx, newSession(t, ctx, store), caps); !errors.Is(err, ErrAtCapacity) || strings.Contains(err.Error(), "standing") {
		t.Fatalf("want the MaxLive refusal, got %v", err)
	}
}
