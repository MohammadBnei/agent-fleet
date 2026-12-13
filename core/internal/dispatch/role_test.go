//go:build integration

package dispatch

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"

	"github.com/MohammadBnei/agent-fleet/core/internal/definitions"
	bridgev1 "github.com/MohammadBnei/ukubi-bridge/proto/gen/go/bridge/v1"
)

// comment is a person's comment on notes pr 7.
func comment(id, login, body string, trusted bool) *bridgev1.CloudEvent {
	e := pr(id, "dev.bnei.forge.issue_comment.created", "human", login, trusted)
	e.Data = []byte(`{"issue":{"title":"Fix it"},"comment":{"body":` + jsonString(body) + `,"html_url":"https://x/7#c"}}`)
	return e
}

func jsonString(s string) string { return "\"" + strings.ReplaceAll(s, "\"", "\\\"") + "\"" }

// roleOpens are the role opens of a run, as role@repo.
func roleOpens(a *fakeAgents) []string {
	var out []string
	for _, o := range a.opens {
		if o.GetRole() != "" {
			out = append(out, o.GetRole()+"@"+o.GetRepo())
		}
	}
	return out
}

// roleReqs are the role opens of a run.
func roleReqs(a *fakeAgents) []*agentfleetv1.OpenRequest {
	var out []*agentfleetv1.OpenRequest
	for _, o := range a.opens {
		if o.GetRole() != "" {
			out = append(out, o)
		}
	}
	return out
}

func roleThread(t *testing.T, d *Dispatcher, role, repo, thread, phase string) string {
	t.Helper()
	var id string
	if err := d.pool.QueryRow(context.Background(), `
		INSERT INTO sessions (repo, role, agent_spec, agent_spec_sha, owner, invoker, thread_key, visibility, trust_set, pod_phase)
		VALUES ($1, $2, '{}', 'sha', 'client:bridge', 'bridge', $3, 'shared', 'BC', $4) RETURNING id`, repo, role, thread, phase).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// ADR-0091 step 6a: an owner's @dev, @reviewer or @ops wakes that role on the event's repo; a label, the foreman, a
// stranger, and an event with no address and no open thread wake nothing and open nothing.
func TestRoleAddress(t *testing.T) {
	d, agents, _, props := setup(t)
	ctx := context.Background()
	// The owner wakes each role, with the role, the repo and no definition.
	if err := d.Handle(ctx, comment("r1", "MohammadBnei", "@dev and @reviewer, @ops too", true)); err != nil {
		t.Fatal(err)
	}
	if got := roleOpens(agents); !slices.Equal(got, []string{"dev@notes", "reviewer@notes", "ops@notes"}) {
		t.Fatalf("role opens %v", got)
	}
	o := agents.opens[slices.IndexFunc(agents.opens, func(o *agentfleetv1.OpenRequest) bool { return o.GetRole() == "dev" })]
	if !o.GetWake() || o.GetDefinition() != "" || o.GetActor() != "MohammadBnei" || o.GetThreadKey() != "forge/MohammadBnei/notes/pr/7" ||
		o.GetIdempotencyKey() != "git.bnei.dev/MohammadBnei/notes:r1:dev@notes" {
		t.Fatalf("open %+v", o)
	}

	// Never a role: the foreman, a label, a word inside another, code, a mention nobody addressed.
	agents.opens = nil
	for _, e := range []*bridgev1.CloudEvent{
		comment("r2", "MohammadBnei", "@foreman do it", true),
		comment("r3", "MohammadBnei", "@developer and a@dev.com and `@dev`", true),
		comment("r4", "MohammadBnei", "no address here", true),
		func() *bridgev1.CloudEvent {
			e := pr("r5", "dev.bnei.forge.pull_request.label_updated", "human", "MohammadBnei", true)
			e.Data = []byte(`{"pull_request":{"labels":[{"name":"dev"},{"name":"ops"},{"name":"reviewer"}]},"sender":{"login":"MohammadBnei"}}`)
			return e
		}(),
	} {
		if err := d.Handle(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	if got := roleOpens(agents); len(got) != 0 {
		t.Fatalf("no address and no thread opened %v", got)
	}

	// A stranger's @dev is no address: nothing opens, nothing is stored, never a proposal.
	if err := d.Handle(ctx, comment("r6", "stranger", "@dev please", false)); err != nil || len(roleOpens(agents)) != 0 {
		t.Fatalf("a stranger's @dev: %v %v", err, agents.opens)
	}
	if open, _ := props.ListOpen(ctx); len(open) != 0 {
		t.Fatalf("%d proposals from a stranger's mention", len(open))
	}

	// A repo core has not synced: nothing.
	foreign := comment("r7", "MohammadBnei", "@dev", true)
	foreign.Subject = "forge/MohammadBnei/elsewhere/pr/1"
	if err := d.Handle(ctx, foreign); err != nil || len(roleOpens(agents)) != 0 {
		t.Fatalf("foreign repo: %v %v", err, agents.opens)
	}
}

// A role with an open bridge thread on the subject takes every event on it as context, and no other role does.
func TestRoleOpenThreadTakesContext(t *testing.T) {
	d, agents, _, _ := setup(t)
	ctx := context.Background()
	roleThread(t, d, "reviewer", "notes", "forge/MohammadBnei/notes/pr/7", "")
	if err := d.Handle(ctx, comment("o1", "stranger", "looks fine", false)); err != nil {
		t.Fatal(err)
	}
	if got := roleOpens(agents); !slices.Equal(got, []string{"reviewer@notes"}) || agents.opens[0].GetWake() {
		t.Fatalf("context to the open thread: %v %+v", got, agents.opens)
	}
	// Its question, while the pod lives, blocks a wake: the event stays context (the blocked query matches role and repo).
	agents.opens = nil
	id := roleThread(t, d, "dev", "notes", "forge/MohammadBnei/notes/pr/7", "POD_PHASE_RUNNING")
	if _, err := d.pool.Exec(ctx, `INSERT INTO transcript (session_id, seq, "from", text, type, idempotency_key) VALUES ($1, 1, 'agent', '?', 'question', 'q1')`, id); err != nil {
		t.Fatal(err)
	}
	if err := d.Handle(ctx, comment("o2", "MohammadBnei", "@dev go on", true)); err != nil {
		t.Fatal(err)
	}
	var devOpen *bool
	for _, o := range agents.opens {
		if o.GetRole() == "dev" {
			w := o.GetWake()
			devOpen = &w
		}
	}
	if devOpen == nil || *devOpen {
		t.Fatalf("a role thread waiting on a person was woken: %v", devOpen)
	}
}

// The alias stays one release: @agent-reviewer by mention and label wakes the reviewer role, unless a definition still
// routes it, which then alone wakes.
func TestReviewerAliasDoesNotDoubleRoute(t *testing.T) {
	d, agents, defs, _ := setup(t)
	ctx := context.Background()
	if err := d.Handle(ctx, comment("a1", "MohammadBnei", "@agent-reviewer take a look", true)); err != nil {
		t.Fatal(err)
	}
	if got := roleOpens(agents); !slices.Equal(got, []string{"reviewer@notes"}) || !agents.opens[len(agents.opens)-1].GetWake() {
		t.Fatalf("the alias without a definition: %v", got)
	}
	label := pr("a2", "dev.bnei.forge.pull_request.label_updated", "human", "MohammadBnei", true)
	label.Data = []byte(`{"pull_request":{"labels":[{"name":"agent-reviewer"}]},"sender":{"login":"MohammadBnei"}}`)
	agents.opens = nil
	if err := d.Handle(ctx, label); err != nil || !slices.Equal(roleOpens(agents), []string{"reviewer@notes"}) {
		t.Fatalf("the alias label: %v %v", err, roleOpens(agents))
	}

	// A per-repo reviewer definition still routes the alias on notes: the role route skips it.
	h := reviewer("agent-reviewer-notes", "MohammadBnei/notes")
	h.Effective.Invokers = []string{Client}
	h.Effective.Owns = &definitions.Owns{Repos: []string{"notes"}}
	h.Effective.Workspace = &definitions.Workspace{Kind: "repo", Repo: "notes"}
	defs.heads = append(defs.heads, h)
	defs.clients[0].Spec.Definitions = append(defs.clients[0].Spec.Definitions, h.Name)
	agents.opens = nil
	if err := d.Handle(ctx, comment("a3", "MohammadBnei", "@agent-reviewer take a look", true)); err != nil {
		t.Fatal(err)
	}
	var woke []string
	for _, o := range agents.opens {
		if o.GetWake() {
			woke = append(woke, o.GetDefinition()+o.GetRole())
		}
	}
	if !slices.Equal(woke, []string{"agent-reviewer-notes"}) {
		t.Fatalf("woke %v, want the definition alone", woke)
	}
	// @reviewer is not the alias: it still opens the role, beside the definition.
	agents.opens = nil
	if err := d.Handle(ctx, comment("a4", "MohammadBnei", "@reviewer", true)); err != nil || !slices.Equal(roleOpens(agents), []string{"reviewer@notes"}) {
		t.Fatalf("@reviewer: %v %v", err, roleOpens(agents))
	}
}

// A role session publishes as agent:<role>@<repo>: its hand-off wakes the role it @mentions on that repo, never itself,
// at most MaxAgentWakes times per thread and role@repo, and only from a publisher whose set lacks A.
func TestRoleHandOffs(t *testing.T) {
	d, agents, defs, _ := setup(t)
	ctx := context.Background()
	defs.clients[0].Spec.Actors.Allow = append(defs.clients[0].Spec.Actors.Allow, "agent:reviewer@notes", "agent:dev@notes")
	seedPublisher(t, d, "h1", "BC")
	seedPublisher(t, d, "h2", "AB")
	hand := func(id, login, text string) *bridgev1.CloudEvent {
		return &bridgev1.CloudEvent{Seq: 2, Id: id, Source: "client/bridge-core", Type: "dev.bnei.agent.review",
			Subject: "forge/MohammadBnei/notes/pr/7", Actor: "agent", ActorLogin: login, ActorTrusted: true, Data: []byte(`{"text":"` + text + `"}`)}
	}
	if err := d.Handle(ctx, hand("h1", "agent:reviewer@notes", "@dev changes: fix it")); err != nil {
		t.Fatal(err)
	}
	if rs := roleReqs(agents); len(rs) != 1 || rs[0].GetRole() != "dev" || !rs[0].GetWake() || rs[0].GetActor() != "agent:reviewer@notes" {
		t.Fatalf("hand-off: %+v", agents.opens)
	}
	// Its publisher holding A: context only.
	agents.opens = nil
	if err := d.Handle(ctx, hand("h2", "agent:reviewer@notes", "@dev changes: fix it")); err != nil {
		t.Fatal(err)
	}
	if rs := roleReqs(agents); len(rs) != 1 || rs[0].GetWake() {
		t.Fatalf("an A publisher woke: %+v", agents.opens)
	}
	// An agent never wakes itself: dev@notes mentioning @dev is no target at all.
	agents.opens = nil
	seedPublisher(t, d, "h3", "BC")
	if err := d.Handle(ctx, hand("h3", "agent:dev@notes", "@dev again")); err != nil || len(roleReqs(agents)) != 0 {
		t.Fatalf("self hand-off: %v %+v", err, agents.opens)
	}
	// The old actor string never wakes a role: the actor must be in actors.allow.
	agents.opens = nil
	seedPublisher(t, d, "h4", "BC")
	if err := d.Handle(ctx, hand("h4", "agent:reviewer@other", "@dev x")); err != nil {
		t.Fatal(err)
	}
	if len(roleReqs(agents)) != 0 {
		t.Fatal("an actor outside actors.allow reached a role")
	}

	// Three wakes per thread keyed role@repo, then context.
	for i := range 3 {
		if _, err := d.pool.Exec(ctx, `INSERT INTO dispatch_decisions (source, event_id, definition, wake, thread, hops, by_agent)
			VALUES ('s', $1, 'ops@notes', true, 'forge/MohammadBnei/notes/pr/7', 1, true)`, "cap"+string(rune('a'+i))); err != nil {
			t.Fatal(err)
		}
	}
	agents.opens = nil
	seedPublisher(t, d, "h5", "BC")
	if err := d.Handle(ctx, hand("h5", "agent:reviewer@notes", "@ops look")); err != nil {
		t.Fatal(err)
	}
	if rs := roleReqs(agents); len(rs) != 1 || rs[0].GetWake() {
		t.Fatalf("the cap: %+v", agents.opens)
	}
}

// A role proposal (no slot) is keyed role@repo, opens as a role thread with the proposal's own set, and a PR's close
// retires it and closes the role threads.
func TestRoleProposalAndClose(t *testing.T) {
	d, agents, _, props := setup(t)
	ctx := context.Background()
	agents.err["dev@notes"] = connect.NewError(connect.CodeResourceExhausted, errors.New("full"))
	if err := d.Handle(ctx, comment("p1", "MohammadBnei", "@dev go", true)); err != nil {
		t.Fatal(err)
	}
	open, _ := props.ListOpen(ctx)
	if len(open) != 1 || open[0].Event == nil || open[0].Event.Definition != "dev@notes" || open[0].Repo != "notes" {
		t.Fatalf("proposals %+v", open)
	}
	p := open[0]
	if _, err := OpenProposal(ctx, agents, &p, "sub-1"); err != nil {
		t.Fatal(err)
	}
	last := agents.opens[len(agents.opens)-1]
	if last.GetRole() != "dev" || last.GetRepo() != "notes" || last.GetDefinition() != "" || agents.sets[len(agents.sets)-1] != "BC" {
		t.Fatalf("admin open %+v set %v", last, agents.sets)
	}
	roleThread(t, d, "reviewer", "notes", "forge/MohammadBnei/notes/pr/7", "")
	closed := pr("p2", "dev.bnei.forge.pull_request.closed", "human", "MohammadBnei", true)
	if err := d.Handle(ctx, closed); err != nil {
		t.Fatal(err)
	}
	if open, _ := props.ListOpen(ctx); len(open) != 0 {
		t.Fatalf("the close left %d proposals", len(open))
	}
	// Only a role with an open thread is closed.
	if !slices.Contains(agents.closes, "reviewer@notes forge/MohammadBnei/notes/pr/7") || slices.Contains(agents.closes, "dev@notes forge/MohammadBnei/notes/pr/7") {
		t.Errorf("closes %v", agents.closes)
	}
}

// A role Open core refuses is skipped only for a wake; refused for a context append it is a nack, as for a definition.
func TestRoleRefusalSkipsWakesOnly(t *testing.T) {
	d, agents, _, _ := setup(t)
	ctx := context.Background()
	agents.err["dev@notes"] = connect.NewError(connect.CodeFailedPrecondition, errors.New("repo is not active"))
	if err := d.Handle(ctx, comment("k1", "MohammadBnei", "@dev go", true)); err != nil {
		t.Fatalf("a refused wake: %v", err)
	}
	roleThread(t, d, "dev", "notes", "forge/MohammadBnei/notes/pr/7", "")
	if err := d.Handle(ctx, comment("k2", "stranger", "just a comment", false)); err == nil || !strings.Contains(err.Error(), "dev@notes") {
		t.Fatalf("a refused context append must nack: %v", err)
	}
}
