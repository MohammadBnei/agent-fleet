//go:build integration

package agentsvc

import (
	"context"
	"testing"

	"github.com/MohammadBnei/agent-fleet/core/internal/decisions"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
)

// docs/adr/0070 §6 (amendment 2026-12-30): a result without `exit` is common
// now — the worker holds its last result, unwritten, while its own background
// work runs — so the seq-rule fallback is for a run an older worker left
// behind, never for a crash or a Stop after a held result. Those read as
// themselves: AGENT_CRASHED, and failed.
func TestResult_HeldResultAfterACrashOrStop(t *testing.T) {
	ctx := context.Background()
	s, store, _, pool := newRoleServer(t)
	transcr := transcript.NewPostgresStore(pool, decisions.OnAppend)
	// ended is a single-shot run whose latest result is a held one (no `exit`),
	// archived the way a finished run is.
	ended := func(t *testing.T, phase string, stopped bool) *sessions.Session {
		t.Helper()
		id, err := store.Create(ctx, sessions.CreateParams{TrustSet: "BC", Repo: "wird", Role: "dev", AgentSpec: []byte("{}"),
			AgentSpecSHA: "sha1", Owner: "client:bot", Invoker: "bot", Visibility: "private", Lifecycle: singleShot})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := transcr.Append(ctx, id, "worker", `{"subtype":"success","result_text":"I wait for the check"}`, "result", ""); err != nil {
			t.Fatal(err)
		}
		if stopped {
			if _, err := pool.Exec(ctx, `UPDATE sessions SET stop_requested_at = now() WHERE id = $1`, id); err != nil {
				t.Fatal(err)
			}
		}
		if phase != "" {
			if err := store.SetPodPhase(ctx, id, phase, ""); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.Archive(ctx, id); err != nil {
			t.Fatal(err)
		}
		row, err := store.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	for _, c := range []struct {
		name  string
		phase string
		stop  bool
		state string
		code  string
	}{
		{"a crash after a held result is AGENT_CRASHED", "POD_PHASE_CRASHED", false, "failed", "AGENT_CRASHED"},
		{"a Stop after a held result is failed", "POD_PHASE_TERMINATED", true, "failed", ""},
		{"an older worker's result still answers the run", "POD_PHASE_TERMINATED", false, "done", ""},
	} {
		out, err := s.result(ctx, ended(t, c.phase, c.stop))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if out.GetState() != c.state || out.GetError().GetCode() != c.code {
			t.Errorf("%s: state %q code %q, want %q %q", c.name, out.GetState(), out.GetError().GetCode(), c.state, c.code)
		}
	}
}
