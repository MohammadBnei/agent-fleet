//go:build integration

package agentsvc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MohammadBnei/agent-fleet/core/internal/auth"
	"github.com/MohammadBnei/agent-fleet/core/internal/dashboard"
	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
	"github.com/MohammadBnei/agent-fleet/core/internal/decisions"
	"github.com/MohammadBnei/agent-fleet/core/internal/definitions"
	"github.com/MohammadBnei/agent-fleet/core/internal/repos"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
	"github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1/agentfleetv1connect"
)

// AnswerDecision through a Connect handler and the authz table: an admin in
// the console answers any decision it can see, console sessions included; a
// member answers by canAnswer, only on the threads it can see, and may
// neither pick a plan's mode on a thread it does not own nor remember an
// approval for the whole definition.
func TestAnswerDecision(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := sessions.NewStore(pool)
	transcr := transcript.NewPostgresStore(pool, decisions.OnAppend)
	if _, err := pool.Exec(ctx, `INSERT INTO repos (name, url) VALUES ('notes', 'https://example.invalid/notes.git')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO agent_definitions (name, sha, spec, effective, valid)
		VALUES ('d', 'sha1', '{}', '{"mode":{"default":"auto","allow":["auto","plan"]}}', true)`); err != nil {
		t.Fatal(err)
	}
	spec := &definitions.Spec{
		Audience:  &definitions.Audience{Group: "shared-notes"},
		Workspace: &definitions.Workspace{Kind: "repo", Repo: "notes"},
		Model:     &definitions.Model{Default: "claude-opus-5", Allow: []string{"claude-opus-5"}},
		Mode:      &definitions.Mode{Default: "auto", Allow: []string{"auto", "plan"}},
		Embed:     &definitions.Embed{Origins: []string{"https://game.bnei.dev"}},
	}
	dash := &noWarm{store: store, Server: dashboard.NewServer(store, nil, transcr, nil, repos.NewStore(pool), nil, nil, nil, sessions.Caps{MaxLive: 5}, nil, nil, nil, "test", "")}
	decs := decisions.NewStore(pool)
	s := &Server{definitions: fakeHeads{{Name: "d", SHA: "sha1", Effective: spec}}, dash: dash, sessions: store, transcr: transcr,
		hub: dashboard.NewHub(), decisions: decs}
	path, h := agentfleetv1connect.NewAgentServiceHandler(s, connect.WithInterceptors(asSub{}))
	mux := http.NewServeMux()
	mux.Handle(path, h)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	c := agentfleetv1connect.NewAgentServiceClient(hs.Client(), hs.URL)

	thread := func(vis string) string {
		r, err := c.CreateThread(ctx, as("alice", &agentfleetv1.CreateThreadRequest{Definition: "d", Visibility: vis}))
		if err != nil {
			t.Fatal(err)
		}
		return r.Msg.GetThread().GetId()
	}
	shared, priv := thread("shared"), thread("private")
	stageAB(t, pool, shared)
	console, err := store.Create(ctx, sessions.CreateParams{TrustSet: "BC", Repo: "notes"})
	if err != nil {
		t.Fatal(err)
	}
	ask := func(id, typ, text string) string {
		seq, err := transcr.Append(ctx, id, "agent", text, typ, "")
		if err != nil {
			t.Fatal(err)
		}
		r, err := decs.Request(ctx, id, seq)
		if err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	const bash = `{"tool":"Bash","input":{"command":"ls"}}`
	answer := func(sub string, m *agentfleetv1.AnswerDecisionRequest) (*transcript.Entry, error) {
		r, err := c.AnswerDecision(ctx, as(sub, m))
		if err != nil {
			return nil, err
		}
		d, _ := decs.Get(ctx, m.GetDecisionId())
		e, _, _ := transcr.ReadSince(ctx, d.SessionID, r.Msg.GetSeq(), 1)
		return &e[0], nil
	}
	code := connect.CodeOf

	consoleReq := ask(console, "permission_request", bash)
	if _, err := answer("alice", &agentfleetv1.AnswerDecisionRequest{DecisionId: consoleReq, Behavior: "allow"}); code(err) != connect.CodeNotFound {
		t.Errorf("a member on a console session: %v", err)
	}
	if e, err := answer("root", &agentfleetv1.AnswerDecisionRequest{DecisionId: consoleReq, Behavior: "allow"}); err != nil || e.Text != `{"behavior":"allow"}` || e.AuthorName != "root@bnei.dev" {
		t.Errorf("admin on a console session: %+v, %v", e, err)
	}
	if _, err := answer("root", &agentfleetv1.AnswerDecisionRequest{DecisionId: consoleReq, Behavior: "deny"}); code(err) != connect.CodeAlreadyExists {
		t.Errorf("answered twice: %v", err)
	}

	privReq := ask(priv, "permission_request", bash)
	if _, err := answer("bob", &agentfleetv1.AnswerDecisionRequest{DecisionId: privReq, Behavior: "allow"}); code(err) != connect.CodeNotFound {
		t.Errorf("bob on alice's private thread: %v", err)
	}
	for _, id := range []string{"not-a-uuid", "00000000-0000-0000-0000-000000000000"} {
		if _, err := answer("root", &agentfleetv1.AnswerDecisionRequest{DecisionId: id, Behavior: "allow"}); code(err) != connect.CodeNotFound {
			t.Errorf("decision %s: %v", id, err)
		}
	}

	// ADR-0091 §4: a member answering into a thread above AB (here BC) is refused; its owner is not.
	// A member's own CreateThread is AB now (F1), so the BC thread is made directly.
	strict, err := store.Create(ctx, sessions.CreateParams{Repo: "notes", DefinitionName: "d", DefinitionSHA: "sha1",
		Owner: "alice", Visibility: "shared", Lifecycle: "resident", TrustSet: "BC"})
	if err != nil {
		t.Fatal(err)
	}
	strictReq := ask(strict, "permission_request", bash)
	if _, err := answer("bob", &agentfleetv1.AnswerDecisionRequest{DecisionId: strictReq, Behavior: "allow"}); code(err) != connect.CodePermissionDenied {
		t.Errorf("bob answering into a BC thread: %v", err)
	}
	if _, err := answer("alice", &agentfleetv1.AnswerDecisionRequest{DecisionId: strictReq, Behavior: "allow"}); err != nil {
		t.Errorf("alice, the owner, answering into her BC thread: %v", err)
	}

	sharedReq := ask(shared, "permission_request", bash)
	if _, err := answer("carol", &agentfleetv1.AnswerDecisionRequest{DecisionId: sharedReq, Behavior: "allow"}); code(err) != connect.CodeNotFound {
		t.Errorf("carol, outside the audience: %v", err)
	}
	if _, err := answer("bob", &agentfleetv1.AnswerDecisionRequest{DecisionId: sharedReq, Behavior: "allow", Scope: "definition"}); code(err) != connect.CodePermissionDenied {
		t.Errorf("bob remembering for the definition: %v", err)
	}
	if _, err := answer("bob", &agentfleetv1.AnswerDecisionRequest{DecisionId: sharedReq, Behavior: "maybe"}); code(err) != connect.CodeInvalidArgument {
		t.Errorf("behavior maybe: %v", err)
	}
	if e, err := answer("bob", &agentfleetv1.AnswerDecisionRequest{DecisionId: sharedReq, Behavior: "deny", Message: "no"}); err != nil || e.Text != `{"behavior":"deny","message":"no"}` {
		t.Errorf("bob on the shared thread: %+v, %v", e, err)
	}

	plan := ask(shared, "permission_request", `{"tool":"ExitPlanMode","input":{"plan":"x"}}`)
	if _, err := answer("bob", &agentfleetv1.AnswerDecisionRequest{DecisionId: plan, Behavior: "allow", Mode: "auto"}); code(err) != connect.CodePermissionDenied {
		t.Errorf("bob picking alice's mode: %v", err)
	}
	if _, err := answer("alice", &agentfleetv1.AnswerDecisionRequest{DecisionId: plan, Behavior: "allow", Mode: "plan"}); err != nil {
		t.Errorf("alice approving into plan: %v", err)
	}
	if got, _ := store.Get(ctx, shared); deref(got.PermissionMode, "") != "plan" {
		t.Errorf("mode after the approval: %s", deref(got.PermissionMode, ""))
	}
	// No mode switches nothing: bob, who may not name a mode, cannot get
	// one (auto is mode.allow's first) by leaving it out.
	plain := ask(shared, "permission_request", `{"tool":"ExitPlanMode","input":{"plan":"y"}}`)
	if e, err := answer("bob", &agentfleetv1.AnswerDecisionRequest{DecisionId: plain, Behavior: "allow"}); err != nil || e.Text != `{"behavior":"allow"}` {
		t.Errorf("bob approving with no mode: %+v, %v", e, err)
	}
	if got, _ := store.Get(ctx, shared); deref(got.PermissionMode, "") != "plan" {
		t.Errorf("mode after a plain approval: %s, want plan", deref(got.PermissionMode, ""))
	}

	headless := thread("shared")
	headReq := ask(headless, "permission_request", bash)
	// An archived session's decisions are gone from the deck, for an admin too.
	if err := store.Archive(ctx, headless); err != nil {
		t.Fatal(err)
	}
	if _, err := answer("root", &agentfleetv1.AnswerDecisionRequest{DecisionId: headReq, Behavior: "allow"}); code(err) != connect.CodeNotFound {
		t.Errorf("admin on an archived session: %v", err)
	}

	q := ask(shared, "question", `{"questions":[{"question":"which?"}]}`)
	if _, err := answer("bob", &agentfleetv1.AnswerDecisionRequest{DecisionId: q, AnswersJson: "[1]"}); code(err) != connect.CodeInvalidArgument {
		t.Errorf("answers not an object: %v", err)
	}
	if e, err := answer("bob", &agentfleetv1.AnswerDecisionRequest{DecisionId: q, AnswersJson: `{"which?":"a"}`}); err != nil || e.Type != "answer" || e.Text != `{"which?":"a"}` {
		t.Errorf("bob answering the question: %+v, %v", e, err)
	}
	if !slices.Equal(dash.warms, []string{shared}) {
		t.Errorf("warms = %v: only the question warms", dash.warms)
	}

	// docs/adr/0082 §5: an interrupted decision says so, and "withdraw" closes
	// it, the owner's or an admin's, with nothing appended and nothing warmed.
	w := ask(shared, "permission_request", `{"tool":"Bash","input":{"command":"w"},"nb":1}`)
	if _, err := transcr.Append(ctx, shared, "human", "stop", "interrupt", ""); err != nil {
		t.Fatal(err)
	}
	if g, err := c.GetDecision(ctx, as("alice", &agentfleetv1.GetDecisionRequest{Id: w})); err != nil || !g.Msg.GetDecision().GetInterrupted() {
		t.Errorf("interrupted decision: %v, %v", g, err)
	}
	latest, _ := transcr.LatestSeq(ctx, shared)
	withdraw := func(sub, id string) error {
		_, err := c.AnswerDecision(ctx, as(sub, &agentfleetv1.AnswerDecisionRequest{DecisionId: id, Behavior: "withdraw"}))
		return err
	}
	if err := withdraw("bob", w); code(err) != connect.CodePermissionDenied {
		t.Errorf("bob withdrawing alice's decision: %v", err)
	}
	if err := withdraw("alice", w); err != nil {
		t.Errorf("alice withdrawing: %v", err)
	}
	if d, _ := decs.Get(ctx, w); d.State != decisions.Withdrawn {
		t.Errorf("after withdraw: %s", d.State)
	}
	if after, _ := transcr.LatestSeq(ctx, shared); after != latest || !slices.Equal(dash.warms, []string{shared}) {
		t.Errorf("withdraw appended (%d -> %d) or warmed (%v)", latest, after, dash.warms)
	}
	if err := withdraw("alice", w); code(err) != connect.CodeAlreadyExists {
		t.Errorf("withdrawn twice: %v", err)
	}
	// Only a permission or a plan withdraws: a question outlives its turn,
	// and its answer is a message whenever it comes.
	if err := withdraw("root", ask(shared, "question", `{"questions":[{"question":"why?"}]}`)); code(err) != connect.CodeInvalidArgument {
		t.Errorf("an admin withdrawing a question: %v", err)
	}
	if err := withdraw("root", ask(shared, "permission_request", `{"tool":"ExitPlanMode","input":{"plan":"z"}}`)); err != nil {
		t.Errorf("an admin withdrawing a plan: %v", err)
	}
	// A client acts on its thread only while still registered for it
	// (docs/adr/0066 §5): testClients lists nobody here.
	botThread, err := store.Create(ctx, sessions.CreateParams{TrustSet: "BC", Repo: "notes", DefinitionName: "d", DefinitionSHA: "sha1", Owner: "client:bot", Visibility: "private"})
	if err != nil {
		t.Fatal(err)
	}
	botReq := ask(botThread, "permission_request", bash)
	if _, err := s.AnswerDecision(withPrincipal(ctx, Principal{Client: "bot"}), connect.NewRequest(&agentfleetv1.AnswerDecisionRequest{DecisionId: botReq, Behavior: "withdraw"})); code(err) != connect.CodePermissionDenied {
		t.Errorf("a de-listed client withdrawing: %v", err)
	}
	if d, _ := decs.Get(ctx, botReq); d.State != decisions.Open {
		t.Errorf("after a refused withdraw: %s", d.State)
	}

	// docs/adr/0082 §5: an admin answers any kind by its card view's option,
	// onto that kind's own answer, here on a thread it does not own.
	opt := thread("private")
	for _, tc := range []struct{ typ, payload, option, want string }{
		{"permission_request", bash, "allow", `{"behavior":"allow"}`},
		{"permission_request", `{"tool":"Bash","input":{"command":"ls"},"nb":1}`, "allow", `"decisionId":"`},
		{"permission_request", `{"tool":"ExitPlanMode","input":{"plan":"x"}}`, "keep_planning", `"behavior":"deny","message":"Keep planning."`},
		{"question", `{"questions":[{"question":"which?","options":[{"label":"red"},{"label":"blue"}]}]}`, "q2", `"blue"`},
	} {
		id := ask(opt, tc.typ, tc.payload)
		if e, err := answer("root", &agentfleetv1.AnswerDecisionRequest{DecisionId: id, OptionId: tc.option}); err != nil || !strings.Contains(e.Text, tc.want) {
			t.Errorf("option %s: %+v, %v", tc.option, e, err)
		}
	}
	// From a surface (docs/adr/0082 §7, amended 2026-12-08): every option is
	// answered in place, Allow once and a plan's Approve included.
	fromSurface := func(m *agentfleetv1.AnswerDecisionRequest) error {
		req := as("root", m)
		req.Header().Set("X-Origin", "https://game.bnei.dev")
		req.Header().Set("X-Surface", "1")
		_, err := c.AnswerDecision(ctx, req)
		return err
	}
	state := func(id string) string {
		d, _ := decs.Get(ctx, id)
		return d.State
	}
	for _, tc := range []struct{ name, payload, option string }{
		{"allow once", bash, "allow"},
		{"deny", bash, "deny"},
		{"plan approve", `{"tool":"ExitPlanMode","input":{"plan":"x"}}`, "approve"},
	} {
		id := ask(opt, "permission_request", tc.payload)
		if err := fromSurface(&agentfleetv1.AnswerDecisionRequest{DecisionId: id, OptionId: tc.option}); err != nil || state(id) != decisions.Answered {
			t.Errorf("a surface, %s: %v, %s", tc.name, err, state(id))
		}
	}
	// Nor does a surface answer by behavior: not withdraw, not an allow,
	// remembered for the session or not, even on the admin's own thread of a
	// definition that embeds the surface and whose audience it is in.
	own, err := store.Create(ctx, sessions.CreateParams{TrustSet: "BC", Repo: "notes", DefinitionName: "d", DefinitionSHA: "sha1", Owner: "root", Visibility: "private"})
	if err != nil {
		t.Fatal(err)
	}
	surface := withPrincipal(ctx, Principal{Member: &auth.Identity{Sub: "root", Groups: []string{auth.RequiredGroup, "shared-notes"}},
		Origin: "https://game.bnei.dev", Surface: true})
	for _, m := range []*agentfleetv1.AnswerDecisionRequest{
		{DecisionId: ask(own, "permission_request", bash)}, // no option id
		{DecisionId: ask(own, "permission_request", `{"tool":"ExitPlanMode","input":{"plan":"x"}}`)},
		{DecisionId: ask(own, "question", `{"questions":[{"question":"which?","options":[{"label":"red"}]}]}`)},
		{DecisionId: ask(own, "permission_request", bash), Behavior: "withdraw"},
		{DecisionId: ask(own, "permission_request", bash), Behavior: "allow", Scope: "session"},
		{DecisionId: ask(own, "permission_request", bash), Behavior: "allow"},
	} {
		if _, err := s.AnswerDecision(surface, connect.NewRequest(m)); code(err) != connect.CodePermissionDenied || state(m.GetDecisionId()) != decisions.Open {
			t.Errorf("a surface's %s: %v, %s", m.GetBehavior(), err, state(m.GetDecisionId()))
		}
	}
}

// stageAB makes a created thread an AB one: the narrowing trigger refuses BC -> AB, so the row is staged with it off
// (throwaway database). A member's answer is allowed only into a thread at AB or below (ADR-0091 §4).
func stageAB(t *testing.T, pool *pgxpool.Pool, id string) {
	t.Helper()
	ctx := context.Background()
	for _, q := range []string{`ALTER TABLE sessions DISABLE TRIGGER sessions_trust_set_narrow`, `UPDATE sessions SET trust_set = 'AB' WHERE id = '` + id + `'`, `ALTER TABLE sessions ENABLE TRIGGER sessions_trust_set_narrow`} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
}
