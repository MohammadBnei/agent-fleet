//go:build integration

package coreserver

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
	"github.com/MohammadBnei/agent-fleet/core/internal/lokiclient"
	"github.com/MohammadBnei/agent-fleet/core/internal/repos"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// consoleSession is a session with no preset: what the console creates (docs/adr/0091 §1). Its repo is owner/name, so
// sessionRepo resolves it without a repos row.
func consoleSession(t *testing.T, repo string) (*Server, string) {
	t.Helper()
	s, id, _ := consoleSessionDB(t, repo)
	return s, id
}

func consoleSessionDB(t *testing.T, repo string) (*Server, string, *pgxpool.Pool) {
	t.Helper()
	pool := dbtest.NewPool(t)
	store := sessions.NewStore(pool)
	id, err := store.Create(context.Background(), sessions.CreateParams{TrustSet: "BC", Repo: repo})
	if err != nil {
		t.Fatal(err)
	}
	return &Server{sessions: store, repos: repos.NewStore(pool)}, id, pool
}

func consoleCaller(id string) context.Context {
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs(mdSessionID, id))
}

// The positive control for the console preset, and its negative half. A session with no preset reaches the forge read
// (through ForgeList, so the test drives the changed path, not mayReach alone) and is refused a role's own tool and a
// standing one. Without the refusal half this would pass on a gate that refuses nothing; without the reach half, on a
// gate that refuses everything.
func TestConsolePreset_ReadsTheForgeAndRefusesARolesOwn(t *testing.T) {
	s, id := consoleSession(t, "MohammadBnei/agent-fleet")
	ctx := consoleCaller(id)
	for _, tool := range []string{"submit_review", "spawn_worker", "speak", "arrange"} {
		if err := s.mayReach(ctx, id, tool); status.Code(err) != codes.PermissionDenied {
			t.Errorf("a session with no preset is offered %s: %v", tool, err)
		}
	}
	f := &fakeProse{}
	s.SetForgeProse(f)
	if _, err := s.ForgeList(ctx, &agentfleetv1.ForgeListRequest{SessionId: id, Repo: "MohammadBnei/agent-fleet", Kind: "pulls"}); err != nil {
		t.Fatalf("a session with no preset lists pulls: %v", err)
	}
	if f.list == nil {
		t.Fatal("the read never reached the provisioner")
	}
	if _, err := s.ForgeList(ctx, &agentfleetv1.ForgeListRequest{SessionId: id, Repo: "no-slash", Kind: "pulls"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("the shape check still runs: %v", err)
	}
}

// A session with no preset reads its own repo's CI log: the same roleCILogs a role session reads, keyed on the
// session's repo (sessionRepo), with the same trusted-run guard. This is the capability the whole change is for.
func TestConsolePreset_ReadsItsOwnCILog(t *testing.T) {
	const sha = "cccccccccccccccccccccccccccccccccccccccc"
	s, id := consoleSession(t, "MohammadBnei/agent-fleet")
	var queried []lokiclient.QueryRequest
	s.loki = &mockLokiClient{queryFunc: func(_ context.Context, r lokiclient.QueryRequest) ([]lokiclient.LogEntry, error) {
		queried = append(queried, r)
		return []lokiclient.LogEntry{{ActionsTask: "7", Msg: "boom", Timestamp: time.Now()}}, nil
	}}
	s.SetForgeProse(&ciRuns{runs: []*agentfleetv1.ForgeCIRun{{Id: 1, HeadSha: sha, TriggerUser: "ukubi-fleet", Created: time.Now().Add(-time.Hour).Format(time.RFC3339)}}})
	res, err := s.ViewLogs(consoleCaller(id), &agentfleetv1.ViewLogsRequest{Job: "forgejo-actions", ActionsTask: sha})
	if err != nil {
		t.Fatalf("a session with no preset reads its own repo's CI log: %v", err)
	}
	if res.GetLogsText() == "" || len(queried) == 0 {
		t.Fatalf("the read reached no Loki: %q %+v", res.GetLogsText(), queried)
	}
	for _, r := range queried {
		if r.Repo != "MohammadBnei/agent-fleet" || r.Job != roleLogJob {
			t.Errorf("a read outside its own repo: %+v", r)
		}
	}
	// A run nobody trusts is never read (a fork PR's job can print a stranger's text): the read fails, and Loki is
	// never asked.
	queried = nil
	s2, id2 := consoleSession(t, "MohammadBnei/agent-fleet")
	s2.loki = s.loki
	s2.SetForgeProse(&ciRuns{runs: []*agentfleetv1.ForgeCIRun{{Id: 2, HeadSha: sha, TriggerUser: "untrusted", Created: time.Now().Add(-time.Hour).Format(time.RFC3339)}}})
	if _, err := s2.ViewLogs(consoleCaller(id2), &agentfleetv1.ViewLogsRequest{Job: "forgejo-actions", ActionsTask: sha}); err == nil || len(queried) != 0 {
		t.Errorf("an untrusted run was read: %v %+v", err, queried)
	}
}

// A session reads another fleet repo's CI log by naming it — the reach forge_ci already has — and a malformed repo
// is refused before the forge or Loki is asked.
func TestConsolePreset_ReadsAnotherReposCILog(t *testing.T) {
	const sha = "dddddddddddddddddddddddddddddddddddddddd"
	s, id := consoleSession(t, "MohammadBnei/agent-fleet")
	var queried []lokiclient.QueryRequest
	s.loki = &mockLokiClient{queryFunc: func(_ context.Context, r lokiclient.QueryRequest) ([]lokiclient.LogEntry, error) {
		queried = append(queried, r)
		return []lokiclient.LogEntry{{ActionsTask: "9", Msg: "boom", Timestamp: time.Now()}}, nil
	}}
	prose := &ciRuns{runs: []*agentfleetv1.ForgeCIRun{{Id: 3, HeadSha: sha, TriggerUser: "ukubi-fleet", Created: time.Now().Add(-time.Hour).Format(time.RFC3339)}}}
	s.SetForgeProse(prose)
	res, err := s.ViewLogs(consoleCaller(id), &agentfleetv1.ViewLogsRequest{Job: "forgejo-actions", ActionsTask: sha, Repo: "MohammadBnei/other"})
	if err != nil {
		t.Fatalf("a session reads another repo's CI log: %v", err)
	}
	if res.GetLogsText() == "" || len(queried) == 0 {
		t.Fatalf("the read reached no Loki: %q %+v", res.GetLogsText(), queried)
	}
	for _, r := range queried {
		if r.Repo != "MohammadBnei/other" {
			t.Errorf("the read did not use the repo the request named: %+v", r)
		}
	}
	// The trust window must be asked about the same repo whose streams are read: decoupled, a trusted run of one repo
	// would vouch for another repo's job output.
	if prose.got.GetRepo() != "MohammadBnei/other" {
		t.Errorf("the trust window was asked about %q, not the repo whose streams were read", prose.got.GetRepo())
	}
	queried = nil
	if _, err := s.ViewLogs(consoleCaller(id), &agentfleetv1.ViewLogsRequest{Job: "forgejo-actions", ActionsTask: sha, Repo: "no-slash"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a malformed repo: %v", err)
	}
	if len(queried) != 0 {
		t.Error("a refused read reached Loki")
	}
}

// publisherKey used to dereference a nil Role, which panics core (there is no recovery interceptor): the moment
// publish_event is offered to a session with no preset, an ordinary tool call would take the process down.
func TestPublishEvent_NoPresetDoesNotPanic(t *testing.T) {
	s, id := consoleSession(t, "MohammadBnei/agent-fleet")
	var key string
	s.SetPublishFunc(func(_ context.Context, _, definition, _, _, _, _ string) (string, bool, int32, error) {
		key = definition
		return "evt", true, 0, nil
	})
	if _, err := s.PublishEvent(consoleCaller(id), &agentfleetv1.PublishEventRequest{SessionId: id, Type: "dev.bnei.agent.test", Subject: "s", Text: "t", IdempotencyKey: "k"}); err != nil {
		t.Fatalf("a session with no preset publishes: %v", err)
	}
	if key != "console@MohammadBnei/agent-fleet" {
		t.Errorf("publisher key: %q", key)
	}
}

// open_issue is in the console preset, so the handler must not refuse what the registry offers (that mismatch is the
// fiction this change removes). The grant is the resource: a session with no preset files in its own repo, and the
// provisioner is never reached for another.
func TestConsolePreset_OpenIssueIsItsOwnRepo(t *testing.T) {
	s, id, pool := consoleSessionDB(t, "MohammadBnei/agent-fleet")
	if _, err := pool.Exec(context.Background(), `INSERT INTO repos (name, url) VALUES
		('agent-fleet', 'https://git.bnei.dev/MohammadBnei/agent-fleet'),
		('other', 'https://git.bnei.dev/MohammadBnei/other')
		ON CONFLICT (name) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	var got *agentfleetv1.CreateIssueRequest
	s.SetIssueFunc(func(_ context.Context, r *agentfleetv1.CreateIssueRequest) (*agentfleetv1.CreateIssueResponse, error) {
		got = r
		return &agentfleetv1.CreateIssueResponse{Url: "https://git.bnei.dev/MohammadBnei/agent-fleet/issues/1"}, nil
	})
	ctx := consoleCaller(id)
	issue := func(repo, key string) *agentfleetv1.OpenIssueRequest {
		return &agentfleetv1.OpenIssueRequest{SessionId: id, Repo: repo, Title: "T", Body: "b", IdempotencyKey: key}
	}
	if _, err := s.OpenIssue(ctx, issue("MohammadBnei/agent-fleet", "k1")); err != nil {
		t.Fatalf("a session with no preset opens an issue on its own repo: %v", err)
	}
	if got == nil {
		t.Fatal("the issue never reached the provisioner")
	}
	got = nil
	if _, err := s.OpenIssue(ctx, issue("MohammadBnei/other", "k2")); status.Code(err) != codes.PermissionDenied {
		t.Errorf("an active repo that is not its own: %v", err)
	}
	if got != nil {
		t.Error("a refused issue reached the provisioner")
	}
}
