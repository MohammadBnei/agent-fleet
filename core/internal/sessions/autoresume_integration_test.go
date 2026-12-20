//go:build integration

package sessions

import (
	"context"
	"testing"

	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
	"github.com/MohammadBnei/agent-fleet/core/internal/decisions"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
)

// docs/adr/0048 §2a: ListAutoResume selects a crashed resident session once per turn.
func TestListAutoResume(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)
	tr := transcript.NewPostgresStore(pool, decisions.OnAppend)
	// mk makes a session that qualifies; the case then breaks one rule.
	mk := func(lifecycle string) string {
		t.Helper()
		// A real resident session: a repo and a role, no definition (definitions are retired).
		p := CreateParams{TrustSet: "BC", Repo: "notes", Role: "dev", Owner: "client:bot", Invoker: "bot", Visibility: "private", Lifecycle: lifecycle}
		if lifecycle == Standing {
			p.DefinitionName, p.DefinitionSHA, p.Role, p.Owner, p.Invoker, p.ThreadKey, p.StartedBy = "a", "sha1", "", "client:standing:a", "standing:a", "main", "root"
		}
		id, err := store.Create(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tr.Append(ctx, id, "human", "go", "discussion", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE sessions SET agent_session_id = 'sdk' WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		if err := store.SetPodPhase(ctx, id, "POD_PHASE_CRASHED", CrashedJobMessage); err != nil {
			t.Fatal(err)
		}
		return id
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	list := func() map[string]int64 {
		t.Helper()
		m, err := store.ListAutoResume(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}

	ok := mk("resident")
	card := mk("resident")
	exec(`INSERT INTO decisions (kind, session_id, request_seq, state, subject) VALUES ('card', $1, 1, 'open', 'x')`, card)
	bad := map[string]string{
		"warm failure": mk("resident"), "standing": mk(Standing), "single-shot": mk("single-shot"),
		"archived": mk("resident"), "swept": mk("resident"), "stopped": mk("resident"),
		"no sdk session": mk("resident"), "open permission": mk("resident"),
	}
	exec(`UPDATE sessions SET pod_message = 'pod create failed: x' WHERE id = $1`, bad["warm failure"])
	exec(`UPDATE sessions SET archived_at = now() WHERE id = $1`, bad["archived"])
	exec(`UPDATE sessions SET swept_at = now() WHERE id = $1`, bad["swept"])
	exec(`UPDATE sessions SET stop_requested_at = now() WHERE id = $1`, bad["stopped"])
	exec(`UPDATE sessions SET agent_session_id = NULL WHERE id = $1`, bad["no sdk session"])
	exec(`INSERT INTO decisions (kind, session_id, request_seq, state, subject) VALUES ('permission', $1, 1, 'open', 'x')`, bad["open permission"])

	got := list()
	if len(got) != 2 || got[ok] != 0 || got[card] != 0 {
		t.Fatalf("listed %v, want only %s and %s at turn 0", got, ok, card)
	}

	// AutoResumeTurn is the same rule for one session.
	if s, listed, err := store.AutoResumeTurn(ctx, ok); err != nil || !listed || s != 0 {
		t.Fatalf("AutoResumeTurn(ok) = %d %v %v, want 0 true", s, listed, err)
	}
	if _, listed, _ := store.AutoResumeTurn(ctx, bad["stopped"]); listed {
		t.Fatal("AutoResumeTurn listed a stopped session")
	}

	// A turn its run already answered is not resumed, even if the Job failed after.
	done := mk("resident")
	if _, err := tr.Append(ctx, done, "agent", "done", "result", ""); err != nil {
		t.Fatal(err)
	}
	if _, listed := list()[done]; listed {
		t.Fatal("listed after the turn's result")
	}

	// The bound: one auto-resume entry per turn.
	if _, err := tr.Append(ctx, ok, "human", AutoResumeText, "discussion", AutoResumeKey(0)); err != nil {
		t.Fatal(err)
	}
	if _, listed := list()[ok]; listed {
		t.Fatal("listed again after its auto-resume entry")
	}
	// An abort does not start a turn, so it does not re-arm.
	if _, err := tr.Append(ctx, ok, "human", "stop", "abort", ""); err != nil {
		t.Fatal(err)
	}
	if _, listed := list()[ok]; listed {
		t.Fatal("an abort re-armed the resume")
	}
	// A new human message starts a new turn: listed again, at the new seq.
	seq, err := tr.Append(ctx, ok, "human", "more", "discussion", "")
	if err != nil {
		t.Fatal(err)
	}
	if s, listed := list()[ok]; !listed || s != seq {
		t.Fatalf("after a new message: %d %v, want seq %d", s, listed, seq)
	}
}
