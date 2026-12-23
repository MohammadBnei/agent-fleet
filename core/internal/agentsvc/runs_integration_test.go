//go:build integration

package agentsvc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
	"github.com/MohammadBnei/agent-fleet/core/internal/decisions"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
	"github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1/agentfleetv1connect"
)

type runFrames struct {
	*connect.ServerStreamForClient[agentfleetv1.WatchRunsResponse]
	t *testing.T
}

// until reads frames until one matches: an append and its activity clock are two writes, so a poll can fall between.
func (f runFrames) until(what string, ok func(*agentfleetv1.WatchRunsResponse) bool) *agentfleetv1.WatchRunsResponse {
	f.t.Helper()
	for f.Receive() {
		if s := f.Msg().String(); strings.Contains(s, "hunter2") || strings.Contains(s, "Bash") {
			f.t.Fatalf("a frame carries a command: %s", s)
		}
		if ok(f.Msg()) {
			return f.Msg()
		}
	}
	f.t.Fatalf("%s: stream ended: %v", what, f.Err())
	return nil
}

func anyFrame(*agentfleetv1.WatchRunsResponse) bool { return true }

func action(kind agentfleetv1.RunActionKind, result agentfleetv1.RunActionResult) func(*agentfleetv1.WatchRunsResponse) bool {
	return func(m *agentfleetv1.WatchRunsResponse) bool {
		return len(m.GetRuns()) == 1 && m.GetRuns()[0].GetLastAction().GetKind() == kind && m.GetRuns()[0].GetLastAction().GetResult() == result
	}
}

func inState(state string) func(*agentfleetv1.WatchRunsResponse) bool {
	return func(m *agentfleetv1.WatchRunsResponse) bool {
		return len(m.GetRuns()) == 1 && m.GetRuns()[0].GetState() == state
	}
}

// The whole path over a real database: a baseline, an action and its result, a reconnect, a run that ends; and
// nothing of a tool's input or output in any frame.
func TestWatchRuns(t *testing.T) {
	fastPoll(t, 50*time.Millisecond)
	ctx, stop := context.WithTimeout(context.Background(), 60*time.Second)
	defer stop()
	pool := dbtest.NewPool(t)
	store := sessions.NewStore(pool)
	transcr := transcript.NewPostgresStore(pool, decisions.OnAppend)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	add := func(id, from, typ, text string) {
		t.Helper()
		if _, err := transcr.Append(ctx, id, from, text, typ, ""); err != nil {
			t.Fatal(err)
		}
		if err := store.TouchActive(ctx, id, from, typ); err != nil {
			t.Fatal(err)
		}
	}
	busy, err := store.Create(ctx, sessions.CreateParams{Repo: "notes", Title: "fix the door", TrustSet: "BC"})
	if err != nil {
		t.Fatal(err)
	}
	asleep, err := store.Create(ctx, sessions.CreateParams{Repo: "notes", TrustSet: "BC"})
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE sessions SET pod_phase = 'POD_PHASE_RUNNING', model = 'm1' WHERE id = $1`, busy)
	add(asleep, "human", "discussion", "a session with no pod is not a run")
	add(busy, "human", "discussion", "go")
	add(busy, "agent", "assistant", `{"kind":"thinking","text":"{\"id\":\"no\",\"tool\":\"Read\"}"}`)

	path, h := agentfleetv1connect.NewAgentServiceHandler(&Server{sessions: store}, connect.WithInterceptors(asSub{}))
	mux := http.NewServeMux()
	mux.Handle(path, h)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	c := agentfleetv1connect.NewAgentServiceClient(hs.Client(), hs.URL)
	open := func(sub string) runFrames {
		t.Helper()
		st, err := c.WatchRuns(ctx, as(sub, &agentfleetv1.WatchRunsRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return runFrames{st, t}
	}

	if st := open("alice"); st.Receive() || connect.CodeOf(st.Err()) != connect.CodePermissionDenied {
		t.Fatalf("a member who is not the owner: %v", st.Err())
	}

	st := open("root")
	base := st.until("baseline", anyFrame).GetRuns()
	if len(base) != 1 {
		t.Fatalf("baseline %v, want the one run with a pod", base)
	}
	if r := base[0]; r.GetId() != busy || r.GetRepo() != "notes" || r.GetModel() != "m1" || r.GetTitle() != "fix the door" ||
		r.GetState() != "working" || r.GetStateSince() == "" || r.GetLastEventAt() == "" || r.GetLastAction() != nil {
		t.Fatalf("baseline run: %v", r)
	}

	const command, read = agentfleetv1.RunActionKind_RUN_ACTION_KIND_COMMAND, agentfleetv1.RunActionKind_RUN_ACTION_KIND_READ
	const noResult, okay, failed = agentfleetv1.RunActionResult_RUN_ACTION_RESULT_OPEN, agentfleetv1.RunActionResult_RUN_ACTION_RESULT_OK, agentfleetv1.RunActionResult_RUN_ACTION_RESULT_FAILED
	add(busy, "agent", "assistant", `{"id":"t1","tool":"Bash","input":{"command":"login hunter2"}}`)
	st.until("call", action(command, noResult))
	add(busy, "agent", "user", `{"toolUseId":"t1","isError":true,"content":"hunter2 \"isError\":false"}`)
	st.until("failed", action(command, failed))
	// Two calls at once: the last one asked for is the action, and the other's result is not its own. The NUL escape
	// is one jsonb would refuse.
	add(busy, "agent", "assistant", `{"id":"t2","tool":"Bash","input":{"command":"hunter2"}}`)
	add(busy, "agent", "assistant", `{"id":"t3","tool":"Read","input":{"file_path":"hunter2 \u0000"}}`)
	add(busy, "agent", "user", `{"toolUseId":"t2","isError":true,"content":"hunter2"}`)
	st.until("parallel", action(read, noResult))
	add(busy, "agent", "user", `{"toolUseId":"t3","isError":false,"content":"hunter2"}`)
	st.until("read", action(read, okay))

	// A reconnect needs no cursor: its first frame is what is true now.
	again := open("root")
	if first := again.until("reconnect", anyFrame); !action(read, okay)(first) {
		t.Fatalf("first frame after a reconnect: %v", first)
	}

	// The turn ends, and the next one has its own start.
	add(busy, "worker", "result", `{"subtype":"success"}`)
	again.until("idle", inState("idle"))
	exec(`UPDATE transcript SET created_at = created_at - interval '1 hour' WHERE session_id = $1`, busy)
	add(busy, "human", "discussion", "once more")
	next := again.until("second turn", inState("working")).GetRuns()[0]
	if at, err := time.Parse(time.RFC3339, next.GetStateSince()); err != nil || time.Since(at) > 10*time.Minute {
		t.Errorf("state_since %q (%v), want the second turn's start", next.GetStateSince(), err)
	}
	if at, err := time.Parse(time.RFC3339, next.GetLastAction().GetAt()); err != nil || time.Since(at) < 50*time.Minute {
		t.Errorf("last action at %q (%v), want an hour ago: a new turn is not a new action", next.GetLastAction().GetAt(), err)
	}

	exec(`UPDATE sessions SET pod_phase = NULL WHERE id = $1`, busy)
	again.until("ended", func(m *agentfleetv1.WatchRunsResponse) bool {
		return len(m.GetRemoved()) == 1 && m.GetRemoved()[0] == busy && len(m.GetRuns()) == 0
	})
	if base := open("root").until("empty baseline", anyFrame); len(base.GetRuns()) != 0 {
		t.Errorf("baseline with no run: %v", base)
	}
}

// Parked and queued runs hold no pod and are still runs; the open question says since when.
func TestRuns_WithoutAPod(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := sessions.NewStore(pool)
	transcr := transcript.NewPostgresStore(pool, decisions.OnAppend)
	mk := func(set string) string {
		t.Helper()
		id, err := store.Create(ctx, sessions.CreateParams{Repo: "notes", TrustSet: "BC", Lifecycle: singleShot,
			Owner: "client:mac", Role: "dev", AgentSpec: []byte("{}"), AgentSpecSHA: "s"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE sessions SET `+set+` WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	parked, queued := mk(`updated_at = now()`), mk(`queued_at = now()`)
	mk(`queued_at = now(), archived_at = now()`) // ended while it waited
	if _, err := transcr.Append(ctx, parked, "agent", `{"questions":[{"question":"which?"}]}`, "question", ""); err != nil {
		t.Fatal(err)
	}
	runs, err := (&Server{sessions: store}).runs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 || runs[0].GetId() != parked || runs[0].GetRole() != "dev" || runs[0].GetState() != "waiting" || runs[0].GetStateSince() == "" ||
		runs[1].GetId() != queued || runs[1].GetState() != "queued" || runs[1].GetStateSince() == "" {
		t.Errorf("runs %v, want the parked one waiting, then the queued one", runs)
	}
}
