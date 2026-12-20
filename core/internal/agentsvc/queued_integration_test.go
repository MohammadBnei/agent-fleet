//go:build integration

package agentsvc

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// queueRun is a run core took and has not started (docs/adr/0092 §4): a single-shot row of the bot's with the queue
// columns set by SQL, the way the queueing path will set them. archived ends it while it waited, with endReason.
func queueRun(t *testing.T, store *sessions.Store, pool *pgxpool.Pool, endReason *string, archived bool) *sessions.Session {
	t.Helper()
	ctx := context.Background()
	id, err := store.Create(ctx, sessions.CreateParams{TrustSet: "BC", Repo: "notes", Role: "dev", AgentSpec: []byte("{}"),
		AgentSpecSHA: "sha1", Owner: "client:bot", Invoker: "bot", Visibility: "private", Lifecycle: singleShot, Issue: 624})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET queued_at = now(), queued_input = 'go', end_reason = $2,
		archived_at = CASE WHEN $3 THEN now() END WHERE id = $1`, id, endReason, archived); err != nil {
		t.Fatal(err)
	}
	row, err := store.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// docs/adr/0092 §4: a run that has not started reads queued; one that ended while queued reads by its end_reason —
// queue_expired as expired, start_refused as failed, anything else (an empty reason included) as cancelled.
func TestQueuedRun_States(t *testing.T) {
	ctx := context.Background()
	s, store, _, pool := newRoleServer(t)
	reason := func(r string) *string { return &r }
	for _, c := range []struct {
		name     string
		reason   *string
		archived bool
		want     string
		code     string
	}{
		{"waiting", nil, false, stateQueued, ""},
		{"queue expired", reason("queue_expired"), true, "expired", "QUEUE_EXPIRED"},
		{"start refused", reason("start_refused"), true, "failed", "START_REFUSED"},
		{"cancelled with no reason", nil, true, "cancelled", ""},
		{"cancelled with another reason", reason("cancelled"), true, "cancelled", ""},
	} {
		out, err := s.result(ctx, queueRun(t, store, pool, c.reason, c.archived))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if out.GetState() != c.want || out.GetError().GetCode() != c.code {
			t.Errorf("%s: state %q code %q, want %q %q", c.name, out.GetState(), out.GetError().GetCode(), c.want, c.code)
		}
	}
}

// docs/adr/0092 §4: a queued run has no pod and no result, so the wait keeps waiting on it exactly as it does on a
// running one, and answers queued when its wait runs out.
func TestQueuedRun_WaitForResultKeepsWaiting(t *testing.T) {
	ctx := context.Background()
	s, store, _, pool := newRoleServer(t)
	row := queueRun(t, store, pool, nil, false)
	bot := withPrincipal(ctx, Principal{Client: "bot"})

	start := time.Now()
	res, err := s.WaitForResult(bot, connect.NewRequest(&agentfleetv1.WaitForResultRequest{ThreadId: row.ID, WaitSeconds: 1}))
	if err != nil {
		t.Fatal(err)
	}
	if res.Msg.GetState() != stateQueued {
		t.Fatalf("a queued run reads %q, want %q", res.Msg.GetState(), stateQueued)
	}
	if waited := time.Since(start); waited < 900*time.Millisecond {
		t.Fatalf("the wait returned after %v: it must keep waiting on a queued run", waited)
	}
}

// docs/adr/0092 §4: GetStatus says queued for a run that has not started, whatever the refused start wrote on the row.
func TestQueuedRun_GetStatus(t *testing.T) {
	ctx := context.Background()
	s, store, _, pool := newRoleServer(t)
	row := queueRun(t, store, pool, nil, false)
	if err := store.SetLastError(ctx, row.ID, "pod create refused"); err != nil {
		t.Fatal(err)
	}
	res, err := s.GetStatus(withPrincipal(ctx, Principal{Client: "bot"}), connect.NewRequest(&agentfleetv1.GetStatusRequest{ThreadId: row.ID}))
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Msg.GetStatus().GetState(); got != stateQueued {
		t.Fatalf("GetStatus of a queued run = %q, want %q", got, stateQueued)
	}
}

// docs/adr/0092 §5-6: Invoke stores what a run is for on the row it creates and answers running; a caller that names
// neither stores neither.
func TestInvoke_StoresIssueAndRef(t *testing.T) {
	ctx := context.Background()
	s, _, _, pool := newRoleServer(t)
	bot := withPrincipal(ctx, Principal{Client: "bot"})
	invoke := func(key string, issue int32, ref string) *agentfleetv1.InvokeResponse {
		t.Helper()
		res, err := s.Invoke(bot, connect.NewRequest(&agentfleetv1.InvokeRequest{Role: "dev", Repo: "wird", Input: "go",
			IdempotencyKey: key, Actor: "MohammadBnei", Issue: issue, Ref: ref}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg
	}
	named := invoke("q1", 624, "owner/ticket-7")
	if named.GetState() != stateRunning {
		t.Errorf("a started run reads %q, want %q", named.GetState(), stateRunning)
	}
	var issue *int32
	var ref *string
	if err := pool.QueryRow(ctx, `SELECT issue, client_ref FROM sessions WHERE id = $1`, named.GetThreadId()).
		Scan(&issue, &ref); err != nil {
		t.Fatal(err)
	}
	if issue == nil || *issue != 624 || ref == nil || *ref != "owner/ticket-7" {
		t.Errorf("stored issue %v ref %v, want 624 and owner/ticket-7", issue, ref)
	}
	none := invoke("q2", 0, "")
	if err := pool.QueryRow(ctx, `SELECT issue, client_ref FROM sessions WHERE id = $1`, none.GetThreadId()).
		Scan(&issue, &ref); err != nil {
		t.Fatal(err)
	}
	if issue != nil || ref != nil {
		t.Errorf("stored issue %v ref %v for a run that named neither, want NULL", issue, ref)
	}
}

// docs/adr/0092 §5-6: the bounds on what a run is for.
func TestInvoke_RefusesBadOrder(t *testing.T) {
	ctx := context.Background()
	s, _, _, _ := newRoleServer(t)
	bot := withPrincipal(ctx, Principal{Client: "bot"})
	long := make([]byte, maxRef+1)
	for i := range long {
		long[i] = 'x'
	}
	for _, c := range []struct {
		name  string
		issue int32
		ref   string
	}{
		{"a negative issue", -1, ""},
		{"a ref past the bound", 1, string(long)},
		{"a NUL in the ref", 1, "a\x00b"},
	} {
		_, err := s.Invoke(bot, connect.NewRequest(&agentfleetv1.InvokeRequest{Role: "dev", Repo: "wird", Input: "go",
			IdempotencyKey: "bad-" + c.name, Actor: "MohammadBnei", Issue: c.issue, Ref: c.ref}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: %v, want InvalidArgument", c.name, err)
		}
	}
}
