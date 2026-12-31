//go:build integration

package coreserver

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
	"github.com/MohammadBnei/agent-fleet/core/internal/decisions"
	"github.com/MohammadBnei/agent-fleet/core/internal/lokiclient"
	"github.com/MohammadBnei/agent-fleet/core/internal/provisionerclient"
	"github.com/MohammadBnei/agent-fleet/core/internal/repos"
	"github.com/MohammadBnei/agent-fleet/core/internal/roles"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

func roleSessionOn(t *testing.T, store *sessions.Store, role, repo string) string {
	t.Helper()
	spec, sha, err := roles.Spec(role, repo, "", "BC", "resident")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := protojson.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	id, err := store.Create(context.Background(), sessions.CreateParams{TrustSet: "BC", Repo: repo, Role: role, AgentSpec: raw, AgentSpecSHA: sha})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func cardReq(id, key string, verb string) *agentfleetv1.DraftCardRequest {
	opt := func(label string, effect *agentfleetv1.CardEffect) *agentfleetv1.CardOption {
		return &agentfleetv1.CardOption{Label: label, Reversible: "yes", Effect: effect}
	}
	return &agentfleetv1.DraftCardRequest{SessionId: id, IdempotencyKey: key, Ask: "which?",
		Subject: &agentfleetv1.CardSubject{Kind: "repo", Repo: "o/r"},
		Options: []*agentfleetv1.CardOption{opt("a", &agentfleetv1.CardEffect{Verb: verb}), opt("b", &agentfleetv1.CardEffect{Verb: "handoff"})}}
}

// ADR-0091 step 5d: every check that took a definition session takes a session with a stored role. A reviewer's
// SubmitReview reaches the repo and thread checks, a dev's is refused at the handler; PublishEvent publishes as
// role@repo from the row; DraftCard works and spends the budget of role@repo; a role never reads the cluster yet.
func TestRoleSessionChecks(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := sessions.NewStore(pool)
	transcr := transcript.NewPostgresStore(pool, decisions.OnAppend)
	s := &Server{sessions: store, transcr: transcr, decisions: decisions.NewStore(pool), provisioner: new(provisionerclient.Client), repos: repos.NewStore(pool)}
	rev := roleSessionOn(t, store, roles.Reviewer, "agent-fleet")
	dev := roleSessionOn(t, store, roles.Dev, "agent-fleet")
	review := func(id, repo string) error {
		_, err := s.SubmitReview(ctx, &agentfleetv1.SubmitReviewRequest{SessionId: id, Repo: repo, Pr: 7,
			HeadSha: "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1", Verdict: "approve", Body: "ok"})
		return err
	}
	// The reviewer's own repo passes the repo check and stops at the thread check (it was not woken on PR 7);
	// another repo stops at the repo check; a dev stops at the grant.
	if err := review(rev, "MohammadBnei/agent-fleet"); status.Code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "not on thread") {
		t.Fatalf("a reviewer on its own repo: %v", err)
	}
	if err := review(rev, "someone-else/agent-fleet"); status.Code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "reviews agent-fleet") {
		t.Fatalf("a reviewer on another owner's repo of the same name: %v", err)
	}
	if err := review(rev, "MohammadBnei/wird"); status.Code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "reviews agent-fleet") {
		t.Fatalf("a reviewer on another repo: %v", err)
	}
	if err := review(dev, "MohammadBnei/agent-fleet"); status.Code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "does not grant submit_review") {
		t.Fatalf("a dev: %v", err)
	}

	var keys []string
	s.SetPublishFunc(func(_ context.Context, _, definition, _, _, _, _ string) (string, bool, int32, error) {
		keys = append(keys, definition)
		return "e1", true, 1, nil
	})
	for _, id := range []string{rev, dev} {
		if _, err := s.PublishEvent(ctx, &agentfleetv1.PublishEventRequest{SessionId: id, Type: "dev.bnei.agent.x", Subject: "s", Text: "t"}); err != nil {
			t.Fatalf("PublishEvent from a role session: %v", err)
		}
	}
	if len(keys) != 2 || keys[0] != "reviewer@agent-fleet" || keys[1] != "dev@agent-fleet" {
		t.Fatalf("publisher keys: %v", keys)
	}

	// A card drafted by a role session; an agent's own raise is refused whatever the writer.
	if _, err := s.DraftCard(ctx, cardReq(rev, "c1", "handoff")); err != nil {
		t.Fatalf("DraftCard from a role session: %v", err)
	}
	for _, verb := range []string{"raise_trust", "raise_budget"} {
		if _, err := s.DraftCard(ctx, cardReq(rev, "c-"+verb, verb)); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("an agent's %s card: %v", verb, err)
		}
	}

	// The card budget is role@repo's: a second dev on the same repo shares it, another repo does not.
	old := decisions.CardBudget
	decisions.CardBudget = 2
	t.Cleanup(func() { decisions.CardBudget = old })
	dev2 := roleSessionOn(t, store, roles.Dev, "agent-fleet")
	other := roleSessionOn(t, store, roles.Dev, "wird")
	for i, id := range []string{dev, dev2} {
		if _, err := s.DraftCard(ctx, cardReq(id, "b"+string(rune('0'+i)), "handoff")); err != nil {
			t.Fatalf("draft %d: %v", i, err)
		}
	}
	if _, err := s.DraftCard(ctx, cardReq(dev, "b9", "handoff")); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("dev@agent-fleet's budget is spent: %v", err)
	}
	if _, err := s.DraftCard(ctx, cardReq(other, "b8", "handoff")); err != nil {
		t.Fatalf("dev@wird has its own budget: %v", err)
	}

	// No owned repo for a role.
	if err := s.mayReach(ctx, dev, "submit_review"); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a dev is granted submit_review: %v", err)
	}
	if err := s.mayReach(ctx, rev, "submit_review"); err != nil {
		t.Fatalf("a reviewer is granted submit_review: %v", err)
	}
	// docs/adr/0091 §1: a session with no preset is judged by the console preset, never by what it is. It is offered
	// what a pod on its own repo can use, and never a role's own or a standing one.
	repoOnly, _ := store.Create(ctx, sessions.CreateParams{TrustSet: "BC", Repo: "r"})
	if err := s.mayReach(ctx, repoOnly, "view_logs"); err != nil {
		t.Fatalf("a session with no preset is offered view_logs: %v", err)
	}
	for _, tool := range []string{"submit_review", "spawn_worker", "speak", "arrange"} {
		if err := s.mayReach(ctx, repoOnly, tool); status.Code(err) != codes.PermissionDenied {
			t.Errorf("a session with no preset is offered %s: %v", tool, err)
		}
	}
}

// A client's role thread is the bridge's, as a definition thread is: PromptSession refuses it. A console role session
// (no invoker) stays promptable.
func TestPromptSession_RefusesClientThreads(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := sessions.NewStore(pool)
	s := &Server{sessions: store, transcr: transcript.NewPostgresStore(pool, decisions.OnAppend)}
	spec, sha, _ := roles.Spec(roles.Dev, "agent-fleet", "", "BC", "resident")
	raw, _ := protojson.Marshal(spec)
	thread, err := store.Create(ctx, sessions.CreateParams{TrustSet: "BC", Repo: "agent-fleet", Role: roles.Dev, AgentSpec: raw, AgentSpecSHA: sha,
		Owner: "client:bot", Visibility: "private", Lifecycle: "resident", Invoker: "bot", ThreadKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	console := roleSessionOn(t, store, roles.Dev, "agent-fleet")
	caller := roleSessionOn(t, store, roles.Ops, "agent-fleet")
	prompt := func(target string) error {
		_, err := s.PromptSession(ctx, &agentfleetv1.PromptSessionRequest{CallerSessionId: caller, TargetSessionId: target, Text: "hi"})
		return err
	}
	if err := prompt(thread); status.Code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "not promptable") {
		t.Fatalf("a role thread was promptable: %v", err)
	}
	if err := prompt(console); err != nil && strings.Contains(err.Error(), "not promptable") {
		t.Fatalf("a console role session must stay promptable: %v", err)
	}
}

// ciRuns is a ForgeProse whose runs listing is fixed, and which records the repo it was asked about. The trust
// window and the streams read must be the same repo, so a test has to be able to see both halves.
type ciRuns struct {
	fakeProse
	runs []*agentfleetv1.ForgeCIRun
	got  *agentfleetv1.ReadForgeCIRequest
}

func (f *ciRuns) ReadForgeCI(_ context.Context, r *agentfleetv1.ReadForgeCIRequest) (*agentfleetv1.ReadForgeCIResponse, error) {
	f.got = r
	return &agentfleetv1.ReadForgeCIResponse{Runs: f.runs}, nil
}

// A role session has no cluster list (ADR-0091 ruling 8), yet reads the forgejo-actions CI log of a run of its own
// repo, by head sha, when the provisioner shows the run as trusted; no other job, no namespace, no task id.
func TestViewLogs_RoleReadsCIJob(t *testing.T) {
	const sha, bad = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	pool := dbtest.NewPool(t)
	store := sessions.NewStore(pool)
	s := &Server{sessions: store}
	var queried []lokiclient.QueryRequest
	s.loki = &mockLokiClient{queryFunc: func(_ context.Context, r lokiclient.QueryRequest) ([]lokiclient.LogEntry, error) {
		queried = append(queried, r)
		if r.Contains != "" {
			return []lokiclient.LogEntry{{ActionsTask: "7", Msg: sha}, {ActionsTask: "7", Msg: sha}}, nil
		}
		return []lokiclient.LogEntry{{Msg: "job output", Timestamp: time.Now()}}, nil
	}}
	s.SetForgeProse(&ciRuns{runs: []*agentfleetv1.ForgeCIRun{
		{Id: 1, HeadSha: sha, TriggerUser: "ukubi-fleet", Created: time.Now().Add(-time.Hour).Format(time.RFC3339)},
		{Id: 2, HeadSha: bad, TriggerUser: "untrusted", Created: time.Now().Add(-48 * time.Hour).Format(time.RFC3339)},
	}})
	id := roleSessionOn(t, store, roles.Dev, "MohammadBnei/agent-fleet")
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(mdSessionID, id))
	res, err := s.ViewLogs(ctx, &agentfleetv1.ViewLogsRequest{Job: "forgejo-actions", ActionsTask: sha})
	if err != nil || !strings.Contains(res.GetLogsText(), "job output") {
		t.Fatalf("a role reading a trusted run's CI log: %q %v", res.GetLogsText(), err)
	}
	if len(queried) != 2 {
		t.Fatalf("want one find query and one per task, got %d", len(queried))
	}
	for _, q := range queried { // every read is scoped to the session's repo
		if q.Repo != "MohammadBnei/agent-fleet" || q.Job != "forgejo-actions" || q.Namespace != "" {
			t.Errorf("unscoped query %+v", q)
		}
	}
	if queried[1].ActionsTask != "7" {
		t.Errorf("task read: %+v", queried[1])
	}
	// the sidecar forwards the namespace a caller gave beside the job; the job query takes none and still reads
	if res, err := s.ViewLogs(ctx, &agentfleetv1.ViewLogsRequest{Job: "forgejo-actions", ActionsTask: sha, Namespace: "agent-fleet"}); err != nil || !strings.Contains(res.GetLogsText(), "job output") {
		t.Errorf("a job with a namespace beside it: %v", err)
	}
	queried = nil
	for name, r := range map[string]*agentfleetv1.ViewLogsRequest{
		"an untrusted run":     {Job: "forgejo-actions", ActionsTask: bad},
		"an unknown sha":       {Job: "forgejo-actions", ActionsTask: strings.Repeat("c", 40)},
		"a task id":            {Job: "forgejo-actions", ActionsTask: "42"},
		"another job":          {Job: "kube-apiserver-audit", ActionsTask: sha},
		"a namespace":          {Component: "core", Namespace: "agent-fleet"},
		"a level with the job": {Job: "forgejo-actions", ActionsTask: sha, Level: "error"},
		"no task":              {Job: "forgejo-actions"},
	} {
		if _, err := s.ViewLogs(ctx, r); err == nil {
			t.Errorf("%s: no error", name)
		}
		if len(queried) != 0 {
			t.Fatalf("%s reached Loki: %+v", name, queried)
		}
	}
}

// The voice writes nothing, so view_logs reads every log Loki holds for it: another namespace, a machine, the CI log of
// any repo, by a word and a level, and says what exists. Dev and reviewer keep the old rule. A value cannot change the
// query (core hands every value to lokiclient quoted; a label name must be a name), and an empty answer says whether
// the name does not exist or nothing matched.
func TestViewLogs_VoiceReadsEveryLog(t *testing.T) {
	pool := dbtest.NewPool(t)
	store := sessions.NewStore(pool)
	s := &Server{sessions: store}
	var queried []lokiclient.QueryRequest
	var lines []lokiclient.LogEntry
	streams := map[string][]string{"namespace": {"argocd", "authentik"}, "job": {"journal", "forgejo-actions"}}
	s.loki = &mockLokiClient{
		queryFunc: func(_ context.Context, r lokiclient.QueryRequest) ([]lokiclient.LogEntry, error) {
			queried = append(queried, r)
			return lines, nil
		},
		labelsFunc: func(name string, labels map[string]string) []string {
			switch {
			case name == "":
				if len(labels) > 0 && labels["namespace"] == "argocd" && labels["job"] != "" {
					return nil // each exists, never together
				}
				return []string{"job", "namespace"}
			default:
				return streams[name]
			}
		},
	}
	as := func(role string) context.Context {
		return metadata.NewIncomingContext(context.Background(), metadata.Pairs(mdSessionID, roleSessionOn(t, store, role, "MohammadBnei/agent-fleet")))
	}
	voice := as(roles.Voice)
	view := func(ctx context.Context, r *agentfleetv1.ViewLogsRequest) (string, error) {
		res, err := s.ViewLogs(ctx, r)
		return res.GetLogsText(), err
	}

	// another namespace, by a word and a level, plain lines back
	lines = []lokiclient.LogEntry{{Timestamp: time.Now(), Line: "plain line, not json", Source: "authentik-server/server"}}
	out, err := view(voice, &agentfleetv1.ViewLogsRequest{Namespace: "authentik", Labels: map[string]string{"pod": "authentik-server"}, Contains: "plain", Level: "error"})
	q := queried[len(queried)-1]
	if err != nil || !strings.Contains(out, "plain line, not json") || q.Labels["namespace"] != "authentik" || q.Labels["pod"] != "authentik-server" || q.Contains != "plain" || q.Level != "error" {
		t.Fatalf("voice, another namespace: %q %v %+v", out, err, q)
	}
	// a machine, and the CI log of another repo with no forge or sha check
	if _, err := view(voice, &agentfleetv1.ViewLogsRequest{Labels: map[string]string{"job": "journal", "host": "pihole"}}); err != nil {
		t.Errorf("a machine: %v", err)
	}
	if _, err := view(voice, &agentfleetv1.ViewLogsRequest{Job: "forgejo-actions", Labels: map[string]string{"repo": "MohammadBnei/ukubi-game"}, Contains: "FAIL"}); err != nil {
		t.Errorf("another repo's CI log: %v", err)
	}

	// the others stay as they were: no namespace, no machine, no other repo
	for _, role := range []string{roles.Dev, roles.Reviewer} {
		before := len(queried)
		for name, r := range map[string]*agentfleetv1.ViewLogsRequest{
			"a namespace": {Component: "app", Namespace: "authentik"},
			"labels":      {Labels: map[string]string{"host": "pihole"}},
			"a list":      {List: "namespace"},
			"a word":      {Job: "forgejo-actions", ActionsTask: strings.Repeat("a", 40), Namespace: "authentik"},
		} {
			if _, err := view(as(role), r); err == nil {
				t.Errorf("%s allowed for %s", name, role)
			}
		}
		if len(queried) != before {
			t.Errorf("%s reached Loki", role)
		}
	}

	// a value cannot change the query, a name must be a label name
	before := len(queried)
	evil := `x"} or {job=~".+"} |= "`
	if _, err := view(voice, &agentfleetv1.ViewLogsRequest{Labels: map[string]string{`job"}`: "x"}}); code(err) != codes.InvalidArgument {
		t.Errorf("a bad label name: %v", err)
	}
	if _, err := view(voice, &agentfleetv1.ViewLogsRequest{Component: "core"}); code(err) != codes.InvalidArgument {
		t.Errorf("component: %v", err)
	}
	if _, err := view(voice, &agentfleetv1.ViewLogsRequest{Labels: map[string]string{"pod": evil}, Namespace: "a", Contains: evil}); err != nil {
		t.Fatal(err)
	}
	if q := queried[len(queried)-1]; len(queried) != before+1 || q.Labels["pod"] != evil || q.Contains != evil {
		t.Errorf("the value was changed on its way to the query: %+v", q)
	}

	// an empty answer says which empty it is
	lines = nil
	for name, c := range map[string]struct {
		req  *agentfleetv1.ViewLogsRequest
		want string
	}{
		"unknown value":   {&agentfleetv1.ViewLogsRequest{Namespace: "argocdd"}, "does not exist"},
		"unknown label":   {&agentfleetv1.ViewLogsRequest{Labels: map[string]string{"colour": "red"}}, "no label \"colour\""},
		"together":        {&agentfleetv1.ViewLogsRequest{Namespace: "argocd", Job: "journal"}, "together"},
		"nothing matched": {&agentfleetv1.ViewLogsRequest{Namespace: "argocd", Contains: "zzz"}, "no line matched the word"},
	} {
		out, err := view(voice, c.req)
		if err != nil || !strings.HasPrefix(out, "No logs found") || !strings.Contains(out, c.want) || strings.Contains(strings.TrimSpace(out), "\n") {
			t.Errorf("%s: %q %v", name, out, err)
		}
	}
	if out, _ := view(voice, &agentfleetv1.ViewLogsRequest{Namespace: "argocdd"}); !strings.Contains(out, "argocd") { // the nearest names
		t.Errorf("no similar name: %q", out)
	}

	// what exists
	out, err = view(voice, &agentfleetv1.ViewLogsRequest{List: "namespace"})
	if err != nil || !strings.Contains(out, "2 values of namespace") || !strings.Contains(out, "argocd\nauthentik") {
		t.Errorf("list: %q %v", out, err)
	}
	if out, _ := view(voice, &agentfleetv1.ViewLogsRequest{List: "labels"}); !strings.Contains(out, "2 label names") {
		t.Errorf("list labels: %q", out)
	}
}

// A session that is not the voice and passes a word, labels or a list is refused, never answered as if it had not: the
// request that fails without the check is one that passes every other rule (a trusted run of its own repo; a repo session).
func TestViewLogs_OthersAreRefusedTheVoicesFields(t *testing.T) {
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	pool := dbtest.NewPool(t)
	store := sessions.NewStore(pool)
	s := &Server{sessions: store}
	var queried []lokiclient.QueryRequest
	s.loki = &mockLokiClient{queryFunc: func(_ context.Context, r lokiclient.QueryRequest) ([]lokiclient.LogEntry, error) {
		queried = append(queried, r)
		return []lokiclient.LogEntry{{ActionsTask: "7", Msg: sha, Timestamp: time.Now()}}, nil
	}}
	s.SetForgeProse(&ciRuns{runs: []*agentfleetv1.ForgeCIRun{{Id: 1, HeadSha: sha, TriggerUser: "ukubi-fleet", Created: time.Now().Add(-time.Hour).Format(time.RFC3339)}}})
	dev := metadata.NewIncomingContext(context.Background(), metadata.Pairs(mdSessionID, roleSessionOn(t, store, roles.Dev, "MohammadBnei/agent-fleet")))
	if _, err := s.ViewLogs(dev, &agentfleetv1.ViewLogsRequest{Job: "forgejo-actions", ActionsTask: sha}); err != nil {
		t.Fatalf("the plain read is allowed: %v", err)
	}
	queried = nil
	for name, r := range map[string]*agentfleetv1.ViewLogsRequest{
		"a word":   {Job: "forgejo-actions", ActionsTask: sha, Contains: "x"},
		"labels":   {Job: "forgejo-actions", ActionsTask: sha, Labels: map[string]string{"repo": "o/other"}},
		"a list":   {Job: "forgejo-actions", ActionsTask: sha, List: "repo"},
		"a repo's": {Component: "worker", Contains: "x"},
	} {
		ctx := dev
		if name == "a repo's" {
			ctx = context.Background()
		}
		if _, err := s.ViewLogs(ctx, r); code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(queried) != 0 {
		t.Errorf("a refused read reached Loki: %+v", queried)
	}
}

// What the voice's read is bounded by and says: a JSON line with no msg is shown raw and found by its word, newest first
// across streams, a head sha is not a task id, a window in days is read (and a bad one refused), and the whole read, the
// explaining of an empty answer included, has one deadline.
func TestViewLogs_VoiceReadShape(t *testing.T) {
	pool := dbtest.NewPool(t)
	store := sessions.NewStore(pool)
	s := &Server{sessions: store}
	now := time.Now()
	var q lokiclient.QueryRequest
	var entries []lokiclient.LogEntry
	s.loki = &mockLokiClient{queryFunc: func(ctx context.Context, r lokiclient.QueryRequest) ([]lokiclient.LogEntry, error) {
		q = r
		if r.Contains == "wait" { // waits for the deadline, and gives up itself if there is none
			select {
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
			}
		}
		return entries, nil
	}, labelsFunc: func(string, map[string]string) []string { return []string{"namespace"} }}
	voice := metadata.NewIncomingContext(context.Background(), metadata.Pairs(mdSessionID, roleSessionOn(t, store, roles.Voice, "MohammadBnei/agent-fleet")))
	// two streams, older first in the first one: the answer is by time
	entries = []lokiclient.LogEntry{
		{Timestamp: now.Add(-3 * time.Minute), Line: "old line", Source: "a/x"},
		{Timestamp: now.Add(-1 * time.Minute), Line: `{"level":"error","event":"boom needle"}`, Source: "b/y"},
		{Timestamp: now.Add(-2 * time.Minute), Line: "middle", Source: "a/x", StreamLevel: "warn"},
	}
	res, err := s.ViewLogs(voice, &agentfleetv1.ViewLogsRequest{Namespace: "n", Contains: "needle", Duration: "7d"})
	out := res.GetLogsText()
	if err != nil || !strings.Contains(out, `boom needle`) || strings.Index(out, "boom needle") > strings.Index(out, "middle") || strings.Index(out, "middle") > strings.Index(out, "old line") {
		t.Fatalf("raw lines, newest first: %q %v", out, err)
	}
	if !strings.Contains(out, "[b/y]") || !strings.Contains(out, "warn") {
		t.Errorf("source and level: %q", out)
	}
	if d := time.Since(q.Start); d < 7*24*time.Hour-time.Minute || d > 7*24*time.Hour+time.Minute {
		t.Errorf("a window of 7d started %v ago", d)
	}
	if _, err := s.ViewLogs(voice, &agentfleetv1.ViewLogsRequest{Namespace: "n", Duration: "7 days"}); err == nil {
		t.Error("a duration that cannot be read was answered")
	}
	if _, err := s.ViewLogs(voice, &agentfleetv1.ViewLogsRequest{Job: "forgejo-actions", ActionsTask: strings.Repeat("a", 40)}); code(err) != codes.InvalidArgument {
		t.Errorf("a head sha as a task id: %v", err)
	}
	// more rows than fit: the oldest are left out and it says how many
	entries = nil
	for i := range 400 {
		entries = append(entries, lokiclient.LogEntry{Timestamp: now.Add(-time.Duration(i) * time.Second), Line: strings.Repeat("x", 300), Source: "p"})
	}
	res, _ = s.ViewLogs(voice, &agentfleetv1.ViewLogsRequest{Namespace: "n", Limit: 1000})
	if out := res.GetLogsText(); len(out) > maxVoiceText+600 || !strings.Contains(out, "older rows left out") {
		t.Errorf("bounded, saying so: %d bytes, %q", len(out), out[max(0, len(out)-120):])
	}
	// one deadline for the read and the explanation of an empty answer
	old := voiceTimeout
	voiceTimeout = 100 * time.Millisecond
	defer func() { voiceTimeout = old }()
	entries = nil
	begin := time.Now()
	res, err = s.ViewLogs(voice, &agentfleetv1.ViewLogsRequest{Namespace: "n", Contains: "wait"})
	if took := time.Since(begin); took > 3*time.Second || err != nil || !strings.HasPrefix(res.GetLogsText(), "No logs found (could not tell") {
		t.Errorf("deadline: %v %q %v", took, res.GetLogsText(), err)
	}
}

// A lookup that failed is not told as an empty answer: whichever call that explains an empty read fails, the answer says it
// could not tell. A read that reached its limit says so, and the twin of a cut answer counts its own rows.
func TestViewLogs_VoiceEmptyAnswerIsHonest(t *testing.T) {
	pool := dbtest.NewPool(t)
	store := sessions.NewStore(pool)
	s := &Server{sessions: store}
	var entries []lokiclient.LogEntry
	m := &mockLokiClient{
		queryFunc:  func(context.Context, lokiclient.QueryRequest) ([]lokiclient.LogEntry, error) { return entries, nil },
		labelsFunc: func(name string, labels map[string]string) []string { return []string{"namespace"} },
	}
	s.loki = m
	voice := metadata.NewIncomingContext(context.Background(), metadata.Pairs(mdSessionID, roleSessionOn(t, store, roles.Voice, "MohammadBnei/agent-fleet")))
	m.labelsFunc = func(name string, labels map[string]string) []string {
		if name == "namespace" {
			return []string{"n"}
		}
		return []string{"namespace"}
	}
	req := &agentfleetv1.ViewLogsRequest{Namespace: "n", Contains: "zzz"}
	if res, _ := s.ViewLogs(voice, req); !strings.Contains(res.GetLogsText(), "no line matched the word") {
		t.Fatalf("the honest empty: %q", res.GetLogsText())
	}
	for _, fail := range []string{"-", "namespace", "*"} { // the names, a label's values, any
		m.labelsFail = fail
		if res, err := s.ViewLogs(voice, req); err != nil || !strings.HasPrefix(res.GetLogsText(), "No logs found (could not tell") {
			t.Errorf("a failed lookup (%s) told as an answer: %q %v", fail, res.GetLogsText(), err)
		}
	}
	m.labelsFail = ""
	// the stream-together lookup is the last call: it fails alone when the names and the values answer
	m.labelsFunc = func(name string, labels map[string]string) []string {
		if name == "" && len(labels) > 0 {
			return nil
		}
		if name == "namespace" {
			return []string{"n"}
		}
		return []string{"namespace"}
	}
	m.labelsFail = ""
	// a read at its limit says so
	now := time.Now()
	entries = []lokiclient.LogEntry{{Timestamp: now, Line: "a", Source: "p"}, {Timestamp: now.Add(-time.Second), Line: "b", Source: "p"}}
	res, _ := s.ViewLogs(voice, &agentfleetv1.ViewLogsRequest{Namespace: "n", Limit: 2})
	if !strings.Contains(res.GetLogsText(), "limit of 2 rows reached") {
		t.Errorf("limit: %q", res.GetLogsText())
	}
	if res, _ := s.ViewLogs(voice, &agentfleetv1.ViewLogsRequest{Namespace: "n", Limit: 3}); strings.Contains(res.GetLogsText(), "limit of") {
		t.Errorf("under the limit: %q", res.GetLogsText())
	}
}

// The twin of a cut answer is counted from its own rows: rows that fit at 500 characters may not fit at 4000.
func TestVoiceTextTwinCountsItsOwnRows(t *testing.T) {
	now := time.Now()
	var es []lokiclient.LogEntry
	for i := range 60 { // 60 rows of 3000 characters: 14000 bytes holds 4, the twin's 256 KiB holds all
		es = append(es, lokiclient.LogEntry{Timestamp: now.Add(-time.Duration(i) * time.Second), Line: strings.Repeat("x", 3000), Source: "p"})
	}
	es[0].Line = strings.Repeat("y", 3500) // cut at 500 in the text, whole in the twin
	text, whole := voiceText(es, 1000, false)
	rows := func(s string) int { return strings.Count(s, " [p] ") }
	for name, s := range map[string]string{"text": text, "whole": whole} {
		var n int
		i := strings.Index(s, " entries")
		if _, err := fmt.Sscanf(s[strings.LastIndex(s[:i], "\n")+1:], "%d entries", &n); err != nil || n != rows(s) {
			t.Errorf("%s says %d entries and shows %d rows (%v)", name, n, rows(s), err)
		}
	}
	if rows(whole) == rows(text) {
		t.Errorf("the twin and the text fit the same rows, so the test shows nothing: %d", rows(text))
	}
}
