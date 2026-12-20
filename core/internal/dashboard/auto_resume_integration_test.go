//go:build integration

package dashboard

import (
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
)

// docs/adr/0048 §2a: AutoResume re-checks the whole rule under the send lock.
// crashed is a role session with a human turn, an SDK session and a Failed-Job crash.
func crashed(t *testing.T, s *Server, store *sessions.Store, pool *pgxpool.Pool) (id string, turn int64) {
	t.Helper()
	ctx := context.Background()
	id = newRole(t, store)
	turn, err := s.transcr.Append(ctx, id, "human", "go", "discussion", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET agent_session_id = 'sdk' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := store.SetPodPhase(ctx, id, "POD_PHASE_CRASHED", sessions.CrashedJobMessage); err != nil {
		t.Fatal(err)
	}
	return id, turn
}

func entries(t *testing.T, pool *pgxpool.Pool, id, key string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM transcript WHERE session_id = $1 AND idempotency_key = $2`, id, key).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAutoResume_WarmsThenAppendsOnce(t *testing.T) {
	ctx := context.Background()
	s, prov, store, pool := newServerPool(t)
	id, turn := crashed(t, s, store, pool)
	if err := s.AutoResume(ctx, id, turn); err != nil {
		t.Fatal(err)
	}
	if prov.createCount() != 1 || entries(t, pool, id, sessions.AutoResumeKey(turn)) != 1 {
		t.Fatalf("creates %d, entries %d, want 1 and 1", prov.createCount(), entries(t, pool, id, sessions.AutoResumeKey(turn)))
	}
}

// (a) the key is already there: no pod, no append.
func TestAutoResume_KeyPresentDoesNothing(t *testing.T) {
	ctx := context.Background()
	s, prov, store, pool := newServerPool(t)
	id, turn := crashed(t, s, store, pool)
	if _, err := s.transcr.Append(ctx, id, "human", sessions.AutoResumeText, "discussion", sessions.AutoResumeKey(turn)); err != nil {
		t.Fatal(err)
	}
	if err := s.AutoResume(ctx, id, turn); err != nil {
		t.Fatal(err)
	}
	if prov.createCount() != 0 || entries(t, pool, id, sessions.AutoResumeKey(turn)) != 1 {
		t.Fatalf("creates %d, want 0 and the one entry", prov.createCount())
	}
}

// (b) the snapshot went stale: a newer human message, or a live pod.
func TestAutoResume_StaleSnapshotDoesNothing(t *testing.T) {
	ctx := context.Background()
	s, prov, store, pool := newServerPool(t)
	id, turn := crashed(t, s, store, pool)
	if _, err := s.transcr.Append(ctx, id, "human", "newer", "discussion", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AutoResume(ctx, id, turn); err != nil {
		t.Fatal(err)
	}
	live, liveTurn := crashed(t, s, store, pool)
	if err := store.SetPodPhase(ctx, live, "POD_PHASE_RUNNING", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AutoResume(ctx, live, liveTurn); err != nil {
		t.Fatal(err)
	}
	if prov.createCount() != 0 || entries(t, pool, id, sessions.AutoResumeKey(turn)) != 0 || entries(t, pool, live, sessions.AutoResumeKey(liveTurn)) != 0 {
		t.Fatalf("a stale resume acted: %d creates", prov.createCount())
	}
}

// (c) a refusal that will repeat consumes the turn with a note, so the session is no longer listed.
func TestAutoResume_PermanentRefusalWritesMarker(t *testing.T) {
	ctx := context.Background()
	s, prov, store, pool := newServerPool(t)
	id, turn := crashed(t, s, store, pool)
	if _, err := pool.Exec(ctx, `UPDATE sessions SET repo = 'no-such-repo' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := s.AutoResume(ctx, id, turn); err == nil {
		t.Fatal("want the refusal returned")
	}
	if prov.createCount() != 0 || entries(t, pool, id, sessions.AutoResumeKey(turn)) != 1 {
		t.Fatalf("creates %d, want 0 and one marker", prov.createCount())
	}
	var text, from string
	if err := pool.QueryRow(ctx, `SELECT text, "from" FROM transcript WHERE session_id = $1 AND idempotency_key = $2`, id, sessions.AutoResumeKey(turn)).Scan(&text, &from); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(text, "auto-resume refused: ") || from != "system" {
		t.Fatalf("marker %q from %q", text, from)
	}
	if listed, err := store.ListAutoResume(ctx); err != nil || len(listed) != 0 {
		t.Fatalf("still listed: %v %v", listed, err)
	}
}

// (d) a full fleet writes nothing: the session is considered again next tick.
func TestAutoResume_CapacityRefusalWritesNothing(t *testing.T) {
	ctx := context.Background()
	s, prov, store, pool := newServerPool(t)
	s.caps = sessions.Caps{MaxLive: 1}
	other := newRole(t, store)
	if _, err := s.WarmIfIdle(ctx, other); err != nil {
		t.Fatal(err)
	}
	before := prov.createCount()
	id, turn := crashed(t, s, store, pool)
	err := s.AutoResume(ctx, id, turn)
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != connect.CodeResourceExhausted {
		t.Fatalf("err %v, want ResourceExhausted", err)
	}
	if prov.createCount() != before || entries(t, pool, id, sessions.AutoResumeKey(turn)) != 0 {
		t.Fatal("a capacity refusal wrote something")
	}
	if listed, _ := store.ListAutoResume(ctx); len(listed) != 1 {
		t.Fatalf("listed %v, want the session again", listed)
	}
}

func keyText(t *testing.T, pool *pgxpool.Pool, id, key string) (text, from string) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT text, "from" FROM transcript WHERE session_id = $1 AND idempotency_key = $2`, id, key).Scan(&text, &from); err != nil {
		t.Fatal(err)
	}
	return
}

// An ambiguous create (the provisioner is unreachable mid-rollout) may have made a pod, which is live and
// boots empty: it gets the resume message like any sender's, and no refusal note.
func TestAutoResume_AmbiguousCreateGetsTheMessage(t *testing.T) {
	ctx := context.Background()
	s, prov, store, pool := newServerPool(t)
	prov.set(func(p *fakeProvisioner) { p.createErr = status.Error(codes.Unavailable, "rolling") })
	id, turn := crashed(t, s, store, pool)
	if err := s.AutoResume(ctx, id, turn); err != nil {
		t.Fatal(err)
	}
	if text, from := keyText(t, pool, id, sessions.AutoResumeKey(turn)); text != sessions.AutoResumeText || from != "human" {
		t.Fatalf("entry %q from %q, want the resume message", text, from)
	}
}

// A provisioner error that is no definite refusal of the session (Internal) writes no note.
func TestAutoResume_InternalErrorWritesNoNote(t *testing.T) {
	ctx := context.Background()
	s, prov, store, pool := newServerPool(t)
	prov.set(func(p *fakeProvisioner) { p.createErr = status.Error(codes.Internal, "boom") })
	id, turn := crashed(t, s, store, pool)
	if err := s.AutoResume(ctx, id, turn); err == nil {
		t.Fatal("want the error returned")
	}
	if entries(t, pool, id, sessions.AutoResumeKey(turn)) != 0 {
		t.Fatal("an internal error wrote an entry")
	}
}
