//go:build integration

package agentsvc

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/MohammadBnei/agent-fleet/core/internal/dashboard"
	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
	"github.com/MohammadBnei/agent-fleet/core/internal/decisions"
	"github.com/MohammadBnei/agent-fleet/core/internal/definitions"
	"github.com/MohammadBnei/agent-fleet/core/internal/repos"
	"github.com/MohammadBnei/agent-fleet/core/internal/roles"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

func newRoleServer(t *testing.T) (*Server, *sessions.Store, *noWarm, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := sessions.NewStore(pool)
	transcr := transcript.NewPostgresStore(pool, decisions.OnAppend)
	for _, q := range []string{
		`INSERT INTO repos (name, url) VALUES ('ukubi-game', 'https://example.invalid/ukubi-game.git'), ('wird', 'https://example.invalid/wird.git') ON CONFLICT (name) DO NOTHING`,
		`INSERT INTO repos (name, url, active) VALUES ('dormant', 'https://example.invalid/dormant.git', false)`,
		`INSERT INTO repos (name, url, cluster_access) VALUES ('infra-bootstrap', 'https://example.invalid/infra.git', true) ON CONFLICT (name) DO UPDATE SET cluster_access = true, active = true`,
		`INSERT INTO agent_definitions (name, sha, spec, effective, valid) VALUES ('d', 'sha1', '{}', '{}', true)`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	spec := &definitions.Spec{
		Invokers:  []string{"bot"},
		Workspace: &definitions.Workspace{Kind: "repo", Repo: "wird"},
		Model:     &definitions.Model{Default: "claude-opus-5", Allow: []string{"claude-opus-5"}},
		Mode:      &definitions.Mode{Default: "auto", Allow: []string{"auto"}},
		Lifecycle: &definitions.AllowList{Allow: []string{"single-shot", "resident"}},
	}
	allow := definitions.AllowList{Allow: []string{"MohammadBnei"}}
	testClients = []definitions.Client{
		{Name: "bot", Spec: definitions.ClientSpec{Actors: allow, Definitions: []string{"d"}}},
		{Name: "other", Spec: definitions.ClientSpec{Actors: allow}},
		{Name: "mac", Spec: definitions.ClientSpec{Actors: allow}},
	}
	t.Cleanup(func() { testClients = nil })
	dash := &noWarm{store: store, Server: dashboard.NewServer(store, nil, transcr, nil, repos.NewStore(pool), nil, nil, nil, sessions.Caps{MaxLive: 50}, nil, nil, nil, "test", "")}
	dash.Server.SetGatewayModels(true)
	s := &Server{definitions: fakeHeads{{Name: "d", SHA: "sha1", Effective: spec}}, dash: dash, opener: dash, sessions: store, transcr: transcr,
		hub: dashboard.NewHub(), decisions: decisions.NewStore(pool)}
	return s, store, dash, pool
}

// docs/adr/0091 step 5d: Open and Invoke take a role and a repo, build the preset's spec, pin its sha on the row, and
// keep the trust of 5a and 5c.
func TestRole_OpenAndInvoke(t *testing.T) {
	ctx := context.Background()
	s, store, dash, pool := newRoleServer(t)
	bot := withPrincipal(ctx, Principal{Client: "bot"})
	mac := withPrincipal(ctx, Principal{Client: "mac"})
	other := withPrincipal(ctx, Principal{Client: "other"})
	code := connect.CodeOf

	open := func(c context.Context, key string, m *agentfleetv1.OpenRequest) (*agentfleetv1.OpenResponse, error) {
		m.ThreadKey, m.IdempotencyKey, m.Message, m.Wake, m.Lifecycle, m.Visibility = "pr-1", key, "go", true, "resident", "private"
		if m.Actor == "" {
			m.Actor = "MohammadBnei"
		}
		r, err := s.Open(c, connect.NewRequest(m))
		if err != nil {
			return nil, err
		}
		return r.Msg, nil
	}

	// A dev role on ukubi-game: the stored preset spec and its sha, the repo, the model, an owner's set BC.
	first, err := open(bot, "k1", &agentfleetv1.OpenRequest{Role: "dev", Repo: "ukubi-game"})
	if err != nil {
		t.Fatalf("open dev: %v", err)
	}
	row, err := store.Get(ctx, first.GetThreadId())
	if err != nil {
		t.Fatal(err)
	}
	wantSpec, wantSHA, err := roles.Spec("dev", "ukubi-game", "", "BC", "")
	if err != nil {
		t.Fatal(err)
	}
	if deref(row.Role, "") != "dev" || deref(row.AgentSpecSHA, "") != wantSHA || row.Repo != "ukubi-game" || row.DefinitionName != nil ||
		deref(row.Model, "") != wantSpec.GetModelAllow()[0] || row.TrustSet != "BC" || deref(row.Invoker, "") != "bot" {
		t.Fatalf("role row: %+v", row)
	}
	role, raw, sha, err := store.RoleSpec(ctx, row.ID)
	if err != nil || role != "dev" || sha != wantSHA {
		t.Fatalf("stored spec: %q %q %v", role, sha, err)
	}
	var stored agentfleetv1.AgentSpec
	if err := protojson.Unmarshal(raw, &stored); err != nil || len(stored.GetSidecarTools()) == 0 {
		t.Fatalf("stored spec: %v %+v", err, &stored)
	}
	for _, tool := range stored.GetSidecarTools() {
		if tool == "submit_review" {
			t.Fatalf("a dev session holds submit_review: %v", stored.GetSidecarTools())
		}
	}
	if len(dash.warms) != 1 {
		t.Fatalf("a waking open warms once: %v", dash.warms)
	}
	// A retry answers the same, starts nothing; the same thread key resumes it.
	if again, err := open(bot, "k1", &agentfleetv1.OpenRequest{Role: "dev", Repo: "ukubi-game"}); err != nil || again.GetThreadId() != first.GetThreadId() || len(dash.warms) != 1 {
		t.Fatalf("retry: %v %v", again, err)
	}
	if next, err := open(bot, "k2", &agentfleetv1.OpenRequest{Role: "dev", Repo: "ukubi-game"}); err != nil || next.GetThreadId() != first.GetThreadId() {
		t.Fatalf("the open thread on (role, repo, key) resumes: %v %v", next, err)
	}
	// Another repo or role is another thread; the same key is no clash.
	if o, err := open(bot, "k3", &agentfleetv1.OpenRequest{Role: "dev", Repo: "wird"}); err != nil || o.GetThreadId() == first.GetThreadId() {
		t.Fatalf("other repo: %v %v", o, err)
	}
	// The same key with another request is refused.
	if _, err := open(bot, "k1", &agentfleetv1.OpenRequest{Role: "reviewer", Repo: "ukubi-game"}); code(err) != connect.CodeFailedPrecondition {
		t.Fatalf("same key, other role: %v", err)
	}

	// A reviewer is offered submit_review.
	rv, err := open(bot, "k4", &agentfleetv1.OpenRequest{Role: "reviewer", Repo: "ukubi-game"})
	if err != nil {
		t.Fatal(err)
	}
	_, rraw, _, _ := store.RoleSpec(ctx, rv.GetThreadId())
	if !strings.Contains(string(rraw), "submit_review") {
		t.Fatalf("a reviewer holds submit_review: %s", rraw)
	}

	// Trust still applies: a guest actor opens AB, an owner BC; no actor on Invoke runs AB.
	g, err := open(bot, "k5", &agentfleetv1.OpenRequest{Role: "ops", Repo: "ukubi-game", Actor: "stranger"})
	if err != nil {
		t.Fatal(err)
	}
	if th, _ := store.Get(ctx, g.GetThreadId()); th.TrustSet != "AB" {
		t.Fatalf("guest role thread: %q", th.TrustSet)
	}
	// ...and a guest never appends to a BC thread: the dev thread above is BC.
	if _, err := open(bot, "k5b", &agentfleetv1.OpenRequest{Role: "dev", Repo: "ukubi-game", Actor: "stranger"}); code(err) != connect.CodePermissionDenied {
		t.Fatalf("a guest wake on a BC role thread: %v", err)
	}
	inv := func(c context.Context, key, actor string, m *agentfleetv1.InvokeRequest) (string, error) {
		m.Input, m.IdempotencyKey, m.Actor = "go", key, actor
		r, err := s.Invoke(c, connect.NewRequest(m))
		if err != nil {
			return "", err
		}
		return r.Msg.GetThreadId(), nil
	}
	for _, c := range []struct{ name, actor, want string }{{"owner", "MohammadBnei", "BC"}, {"guest", "stranger", "AB"}, {"none", "", "AB"}} {
		id, err := inv(bot, "i-"+c.name, c.actor, &agentfleetv1.InvokeRequest{Role: "dev", Repo: "wird"})
		if err != nil {
			t.Fatalf("invoke %s: %v", c.name, err)
		}
		th, _ := store.Get(ctx, id)
		if th.TrustSet != c.want || deref(th.Lifecycle, "") != singleShot || deref(th.Role, "") != "dev" {
			t.Errorf("invoke as %s: %+v", c.name, th)
		}
	}

	// Refused: unknown role, foreman, a repo that is not a fleet repo, an inactive one, a model outside the ceiling,
	// both and neither of definition and role.
	for _, c := range []struct {
		name string
		m    *agentfleetv1.OpenRequest
		want connect.Code
	}{
		{"unknown role", &agentfleetv1.OpenRequest{Role: "wizard", Repo: "wird"}, connect.CodeInvalidArgument},
		{"foreman", &agentfleetv1.OpenRequest{Role: "foreman", Repo: "wird"}, connect.CodeInvalidArgument},
		{"not a fleet repo", &agentfleetv1.OpenRequest{Role: "dev", Repo: "nowhere"}, connect.CodeInvalidArgument},
		{"inactive repo", &agentfleetv1.OpenRequest{Role: "dev", Repo: "dormant"}, connect.CodeFailedPrecondition},
		{"no repo", &agentfleetv1.OpenRequest{Role: "dev"}, connect.CodeInvalidArgument},
		{"model outside the ceiling", &agentfleetv1.OpenRequest{Role: "dev", Repo: "wird", Model: "gpt-9"}, connect.CodeInvalidArgument},
		{"a Claude model on a gateway client", &agentfleetv1.OpenRequest{Role: "dev", Repo: "wird", Model: "claude-opus-5-5"}, connect.CodeInvalidArgument},
		{"both", &agentfleetv1.OpenRequest{Role: "dev", Repo: "wird", Definition: "d"}, connect.CodeInvalidArgument},
		{"neither", &agentfleetv1.OpenRequest{}, connect.CodeInvalidArgument},
	} {
		if _, err := open(bot, "bad-"+c.name, c.m); code(err) != c.want {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
	if _, err := inv(bot, "bad-inv", "MohammadBnei", &agentfleetv1.InvokeRequest{Role: "dev", Repo: "wird", Definition: "d"}); code(err) != connect.CodeInvalidArgument {
		t.Errorf("invoke with both: %v", err)
	}
	if _, err := inv(bot, "bad-inv2", "MohammadBnei", &agentfleetv1.InvokeRequest{Role: "foreman", Repo: "wird"}); code(err) != connect.CodeInvalidArgument {
		t.Errorf("invoke foreman: %v", err)
	}
	// The Mac's client may name a Claude model; a gateway model is fine for everyone.
	if _, err := open(mac, "mac-claude", &agentfleetv1.OpenRequest{Role: "dev", Repo: "wird", Model: "claude-opus-5-5"}); err != nil {
		t.Errorf("mac with a Claude model: %v", err)
	}
	if _, err := open(bot, "bot-gw", &agentfleetv1.OpenRequest{Role: "dev", Repo: "wird", Model: "kimi-k2-7-code", ThreadKey: "gw"}); err != nil {
		t.Errorf("bot with a gateway model: %v", err)
	}
	// A definition-only caller still works, and a role call never needs the definition's invokers.
	if _, err := open(bot, "def-ok", &agentfleetv1.OpenRequest{Definition: "d"}); err != nil {
		t.Errorf("a definition-only open: %v", err)
	}
	if _, err := open(other, "def-no", &agentfleetv1.OpenRequest{Definition: "d"}); code(err) != connect.CodeNotFound {
		t.Errorf("a client that may not open d: %v", err)
	}
	if _, err := open(other, "other-role", &agentfleetv1.OpenRequest{Role: "dev", Repo: "wird"}); err != nil {
		t.Errorf("any client may name a role: %v", err)
	}

	// A release that changes the preset moves the sha: a waking open replaces the thread (docs/adr/0091 §7).
	if _, err := pool.Exec(ctx, `UPDATE sessions SET agent_spec_sha = 'old' WHERE id = $1`, first.GetThreadId()); err != nil {
		t.Fatal(err)
	}
	replaced, err := open(bot, "k6", &agentfleetv1.OpenRequest{Role: "dev", Repo: "ukubi-game"})
	if err != nil || replaced.GetThreadId() == first.GetThreadId() {
		t.Fatalf("a moved spec sha starts a new thread: %v %v", replaced, err)
	}
	if old, _ := store.Get(ctx, first.GetThreadId()); old.ArchivedAt == nil {
		t.Fatal("the old thread is archived")
	}

	// CloseThread by role and repo.
	if _, err := s.CloseThread(bot, connect.NewRequest(&agentfleetv1.CloseThreadRequest{Role: "dev", Repo: "ukubi-game", ThreadKey: "pr-1"})); err != nil {
		t.Fatalf("close: %v", err)
	}
	if th, _ := store.Get(ctx, replaced.GetThreadId()); th.ArchivedAt == nil {
		t.Fatal("close archives the role thread")
	}
	if _, err := s.CloseThread(bot, connect.NewRequest(&agentfleetv1.CloseThreadRequest{Role: "dev", Repo: "ukubi-game", ThreadKey: "pr-1"})); err == nil {
		t.Fatal("a second close finds no thread")
	}
	if _, err := s.CloseThread(bot, connect.NewRequest(&agentfleetv1.CloseThreadRequest{Role: "dev", ThreadKey: "pr-1"})); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("close with no repo: %v", err)
	}
}

// A role thread is readable by its own client, and by no other.
func TestRole_ThreadIsTheClients(t *testing.T) {
	ctx := context.Background()
	s, _, _, _ := newRoleServer(t)
	bot := withPrincipal(ctx, Principal{Client: "bot"})
	other := withPrincipal(ctx, Principal{Client: "other"})
	r, err := s.Invoke(bot, connect.NewRequest(&agentfleetv1.InvokeRequest{Role: "dev", Repo: "wird", Input: "go", IdempotencyKey: "r1", Actor: "MohammadBnei"}))
	if err != nil {
		t.Fatal(err)
	}
	id := r.Msg.GetThreadId()
	if res, err := s.WaitForResult(bot, connect.NewRequest(&agentfleetv1.WaitForResultRequest{ThreadId: id})); err != nil || res.Msg.GetState() != "running" {
		t.Fatalf("WaitForResult by the owner: %v %v", res, err)
	}
	if tr, err := s.GetTranscript(bot, connect.NewRequest(&agentfleetv1.AgentServiceGetTranscriptRequest{ThreadId: id})); err != nil || len(tr.Msg.GetEntries()) == 0 {
		t.Fatalf("GetTranscript by the owner: %v %v", tr, err)
	}
	if _, err := s.WaitForResult(other, connect.NewRequest(&agentfleetv1.WaitForResultRequest{ThreadId: id})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("WaitForResult by another client: %v", err)
	}
	if _, err := s.GetTranscript(other, connect.NewRequest(&agentfleetv1.AgentServiceGetTranscriptRequest{ThreadId: id})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("GetTranscript by another client: %v", err)
	}
}

// A character's role spawn keeps the character's set; any role but foreman, and a repo is required; the caps stay.
func TestRole_SpawnWorker(t *testing.T) {
	ctx := context.Background()
	s, store, _, pool := newRoleServer(t)
	if _, err := pool.Exec(ctx, `INSERT INTO agent_definitions (name, sha, spec, effective, valid) VALUES
		('ops', 'sha1', '{}', '{"lifecycle":{"allow":["standing"]},"spawns":{"allow":["d"]},"limits":{"spawns":{"perHour":2}}}', true)`); err != nil {
		t.Fatal(err)
	}
	start := func(set string) string {
		id, err := store.Create(ctx, sessions.CreateParams{Repo: "wird", PermissionMode: "default", DefinitionName: "ops", DefinitionSHA: "sha1",
			Owner: "client:standing:ops", Visibility: "private", Lifecycle: sessions.Standing, Invoker: "standing:ops", ThreadKey: "main", StartedBy: "root", TrustSet: set})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	ab := start("AB")
	id, err := s.SpawnWorker(ctx, ab, "", "dev", "ukubi-game", "", "do it", "s1")
	if err != nil {
		t.Fatalf("role spawn: %v", err)
	}
	run, _ := store.Get(ctx, id)
	if run.TrustSet != "AB" || deref(run.Role, "") != "dev" || run.Repo != "ukubi-game" || deref(run.Invoker, "") != "standing:ops" || deref(run.Lifecycle, "") != singleShot {
		t.Fatalf("the run is the character's, single-shot, with its set: %+v", run)
	}
	if again, err := s.SpawnWorker(ctx, ab, "", "dev", "ukubi-game", "", "do it", "s1"); err != nil || again != id {
		t.Fatalf("a retry returns the run: %v %v", again, err)
	}
	code := connect.CodeOf
	if _, err := s.SpawnWorker(ctx, ab, "", "foreman", "wird", "", "x", "s2"); code(err) != connect.CodeInvalidArgument {
		t.Errorf("foreman: %v", err)
	}
	if _, err := s.SpawnWorker(ctx, ab, "", "dev", "", "", "x", "s3"); code(err) != connect.CodeInvalidArgument {
		t.Errorf("no repo: %v", err)
	}
	if _, err := s.SpawnWorker(ctx, ab, "d", "dev", "wird", "", "x", "s4"); code(err) != connect.CodeInvalidArgument {
		t.Errorf("both: %v", err)
	}
	// The hourly cap (2) still counts role runs: s1 above is one, this is the second, the third is refused.
	if _, err := s.SpawnWorker(ctx, ab, "", "ops", "wird", "", "second", "s5"); err != nil {
		t.Fatalf("second: %v", err)
	}
	if _, err := s.SpawnWorker(ctx, ab, "", "ops", "wird", "", "third", "s6"); code(err) != connect.CodeResourceExhausted {
		t.Errorf("third: %v", err)
	}
}

// A role thread's set is fixed at create: a lower wake (a guest) never appends to an owner's thread, and an owner
// never reads a guest thread up.
func TestRole_LowerWakeRefused(t *testing.T) {
	ctx := context.Background()
	s, store, dash, _ := newRoleServer(t)
	bot := withPrincipal(ctx, Principal{Client: "bot"})
	open := func(key, actor string) (*agentfleetv1.OpenResponse, error) {
		r, err := s.Open(bot, connect.NewRequest(&agentfleetv1.OpenRequest{Role: "dev", Repo: "wird", ThreadKey: "t", Message: "go", Wake: true,
			Lifecycle: "resident", Visibility: "private", IdempotencyKey: key, Actor: actor}))
		if err != nil {
			return nil, err
		}
		return r.Msg, nil
	}
	owner, err := open("o1", "MohammadBnei")
	if err != nil {
		t.Fatal(err)
	}
	warms := len(dash.warms)
	if _, err := open("g1", "stranger"); connect.CodeOf(err) != connect.CodePermissionDenied || len(dash.warms) != warms {
		t.Fatalf("a guest wake on a BC role thread: %v (warms %d -> %d)", err, warms, len(dash.warms))
	}
	if th, _ := store.Get(ctx, owner.GetThreadId()); th.TrustSet != "BC" {
		t.Fatalf("the thread's set moved: %q", th.TrustSet)
	}
}

// A repo set inactive after a role thread opened still takes context into it; a wake there is refused, and an
// inactive repo never gets a new thread.
func TestRole_InactiveRepoTakesContextNotWakes(t *testing.T) {
	ctx := context.Background()
	s, _, _, pool := newRoleServer(t)
	bot := withPrincipal(ctx, Principal{Client: "bot"})
	open := func(key string, wake bool) (*agentfleetv1.OpenResponse, error) {
		r, err := s.Open(bot, connect.NewRequest(&agentfleetv1.OpenRequest{Role: "dev", Repo: "wird", ThreadKey: "pr-9", IdempotencyKey: key,
			Message: "hi", Wake: wake, Actor: "MohammadBnei", Lifecycle: "resident", Visibility: "shared"}))
		if err != nil {
			return nil, err
		}
		return r.Msg, nil
	}
	first, err := open("i1", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE repos SET active = false WHERE name = 'wird'`); err != nil {
		t.Fatal(err)
	}
	if got, err := open("i2", false); err != nil || got.GetThreadId() != first.GetThreadId() {
		t.Fatalf("context to an open thread on an inactive repo: %v %v", got, err)
	}
	if _, err := open("i3", true); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("a wake on an inactive repo: %v", err)
	}
}

// The live smoke of step 5d: the Mac's client invokes a dev role on agent-fleet with a title, no thread key, an owner actor.
func TestRole_InvokeSmoke(t *testing.T) {
	ctx := context.Background()
	s, store, _, pool := newRoleServer(t)
	if _, err := pool.Exec(ctx, `INSERT INTO repos (name, url) VALUES ('agent-fleet', 'https://example.invalid/agent-fleet.git') ON CONFLICT (name) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	mac := withPrincipal(ctx, Principal{Client: "mac"})
	r, err := s.Invoke(mac, connect.NewRequest(&agentfleetv1.InvokeRequest{Role: "dev", Repo: "agent-fleet", Input: "go", Title: "5d role smoke", IdempotencyKey: "smoke-5d-role-1", Actor: "MohammadBnei"}))
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	th, err := store.Get(ctx, r.Msg.GetThreadId())
	if err != nil || deref(th.Role, "") != "dev" || th.Repo != "agent-fleet" {
		t.Fatalf("row: %+v %v", th, err)
	}
}
