//go:build integration

package coreserver

import (
	"context"
	"strings"
	"testing"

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

	// No cluster read, no log namespace, no owned repo for a role.
	if _, err := s.AuthorizeKubeRead(ctx, &agentfleetv1.AuthorizeKubeReadRequest{SessionId: dev}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a role reads the cluster: %v", err)
	}
	if _, err := s.granted(ctx, dev, "submit_review"); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a dev is granted submit_review: %v", err)
	}
	if spec, err := s.granted(ctx, rev, "submit_review"); err != nil || spec.Cluster != nil || spec.Owns != nil || spec.Spawns != nil {
		t.Fatalf("a reviewer's granted spec: %+v %v", spec, err)
	}
	// A role session is an agent session for the sidecar, so the repo session's old pass is gone: ViewLogs on a
	// namespace needs cluster.logNamespaces, which a role lacks.
	repoOnly, _ := store.Create(ctx, sessions.CreateParams{TrustSet: "BC", Repo: "r"})
	if _, err := s.granted(ctx, repoOnly, "view_logs"); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a console session is neither: %v", err)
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

// A role session has no cluster list (ADR-0091 ruling 8), yet reads the forgejo-actions CI log by task id through
// view_logs; no other job, no namespace, and not without the task.
func TestViewLogs_RoleReadsCIJob(t *testing.T) {
	pool := dbtest.NewPool(t)
	store := sessions.NewStore(pool)
	s := &Server{sessions: store}
	s.loki = &mockLokiClient{queryFunc: func(context.Context, lokiclient.QueryRequest) ([]lokiclient.LogEntry, error) { return nil, nil }}
	id := roleSessionOn(t, store, roles.Dev, "agent-fleet")
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(mdSessionID, id))
	if _, err := s.ViewLogs(ctx, &agentfleetv1.ViewLogsRequest{Job: "forgejo-actions", ActionsTask: "42"}); err != nil {
		t.Fatalf("a role reading the CI job: %v", err)
	}
	for name, r := range map[string]*agentfleetv1.ViewLogsRequest{
		"another job":   {Job: "kube-apiserver-audit", ActionsTask: "42"},
		"a job with ns": {Job: "forgejo-actions", ActionsTask: "42", Namespace: "agent-fleet"},
		"a namespace":   {Component: "core", Namespace: "agent-fleet"},
	} {
		if _, err := s.ViewLogs(ctx, r); status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s: %v, want PermissionDenied", name, err)
		}
	}
	if _, err := s.ViewLogs(ctx, &agentfleetv1.ViewLogsRequest{Job: "forgejo-actions"}); err == nil {
		t.Error("a job without a task reached Loki")
	}
}
