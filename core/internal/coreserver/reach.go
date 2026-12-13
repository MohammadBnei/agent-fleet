package coreserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/MohammadBnei/agent-fleet/core/internal/definitions"
	"github.com/MohammadBnei/agent-fleet/core/internal/errkeys"
	"github.com/MohammadBnei/agent-fleet/core/internal/lokiclient"
	"github.com/MohammadBnei/agent-fleet/core/internal/promclient"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// A standing character's reach (docs/adr/0084 §6). Every method here is granted per definition through
// sidecarTools and acts for the character's own session, on the lease.

// Spawner is agentsvc.Server's spawn half.
type Spawner interface {
	SpawnWorker(ctx context.Context, characterID, definition, role, repo, model, input, key string) (string, error)
	SpawnResult(ctx context.Context, characterID, threadID string, wait time.Duration) (*agentfleetv1.WaitForResultResponse, error)
}

func (s *Server) SetSpawner(sp Spawner) { s.spawner = sp }

// Speaker is agentsvc.Server's game channel: the line goes to the owner's open browser streams, never anywhere else
// (docs/adr/0084 §7). delivered is whether one was watching.
type Speaker interface {
	Speak(ctx context.Context, characterID, text, face, key string) (delivered bool, err error)
}

func (s *Server) SetSpeaker(sp Speaker) { s.speaker = sp }

// SetIssueFunc is the provisioner's CreateIssue, injected so core holds no GitHub credential.
func (s *Server) SetIssueFunc(f func(ctx context.Context, req *agentfleetv1.CreateIssueRequest) (*agentfleetv1.CreateIssueResponse, error)) {
	s.createIssue = f
}

// ForgeProse is the provisioner's author-filtered issue and PR surface, which withholds every untrusted author's
// prose below this interface: core relays it and holds no forge credential.
type ForgeProse interface {
	ListForgeItems(ctx context.Context, req *agentfleetv1.ListForgeItemsRequest) (*agentfleetv1.ListForgeItemsResponse, error)
	ReadForgeItem(ctx context.Context, req *agentfleetv1.ReadForgeItemRequest) (*agentfleetv1.ReadForgeItemResponse, error)
	CommentForgeItem(ctx context.Context, req *agentfleetv1.CommentForgeItemRequest) (*agentfleetv1.CommentForgeItemResponse, error)
	ReadForgeCI(ctx context.Context, req *agentfleetv1.ReadForgeCIRequest) (*agentfleetv1.ReadForgeCIResponse, error)
}

func (s *Server) SetForgeProse(f ForgeProse) { s.forgeProse = f }

// SetMetrics is core's promclient, for QueryMetrics.
func (s *Server) SetMetrics(q promclient.Querier) { s.metrics = q }

// granted is the session's pinned spec when it is an open definition session, or a session with a stored role, whose
// spec lists tool in sidecarTools. A role's spec holds the tool list alone (definitions.RoleSpec).
func (s *Server) granted(ctx context.Context, sessionID, tool string) (*definitions.Spec, error) {
	t, err := s.sessions.Get(ctx, sessionID)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "session %s: %v", sessionID, err)
	}
	if !t.HasSpec() || t.ArchivedAt != nil {
		return nil, status.Error(codes.PermissionDenied, "only an open definition or role session may do this")
	}
	var eff definitions.Spec
	if t.Role != nil {
		_, raw, _, err := s.sessions.RoleSpec(ctx, sessionID)
		if err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "role spec of %s: %v", sessionID, err)
		}
		spec, err := definitions.RoleSpec(raw)
		if err != nil {
			return nil, err
		}
		eff = *spec
	} else {
		raw, _, err := s.sessions.PinnedEffective(ctx, sessionID)
		if err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "definition of %s: %v", sessionID, err)
		}
		if err := json.Unmarshal(raw, &eff); err != nil {
			return nil, fmt.Errorf("definition spec of %s: %w", sessionID, err)
		}
	}
	if !slices.Contains(eff.SidecarTools, tool) {
		return nil, status.Errorf(codes.PermissionDenied, "this definition does not grant %s", tool)
	}
	return &eff, nil
}

// grpcErr gives a connect error (agentsvc's) its gRPC status, code for code.
func grpcErr(err error) error {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return status.Error(codes.Code(ce.Code()), ce.Message())
	}
	return err
}

// SpawnWorker starts a run of a definition on the character's spawns.allow.
func (s *Server) SpawnWorker(ctx context.Context, req *agentfleetv1.SpawnWorkerRequest) (*agentfleetv1.SpawnWorkerResponse, error) {
	if s.spawner == nil {
		return nil, status.Error(codes.Unavailable, "spawning is not wired")
	}
	spec, err := s.granted(ctx, req.GetSessionId(), "spawn_worker")
	if err != nil {
		return nil, err
	}
	switch {
	case (req.GetDefinition() == "") == (req.GetRole() == ""):
		return nil, status.Error(codes.InvalidArgument, "exactly one of definition and role is required")
	case req.GetRole() != "" && req.GetRepo() == "":
		return nil, status.Error(codes.InvalidArgument, "a role spawn names its repo")
	case req.GetRole() == "" && !spec.MaySpawn(req.GetDefinition()):
		return nil, status.Errorf(codes.PermissionDenied, "%s is not on this definition's spawns.allow", req.GetDefinition())
	}
	if req.GetInput() == "" {
		return nil, status.Error(codes.InvalidArgument, "input is required")
	}
	if req.GetIdempotencyKey() == "" {
		return nil, status.Error(codes.InvalidArgument, "idempotency_key is required")
	}
	s.noteEffect(ctx, req.GetSessionId(), req.GetIdempotencyKey())
	id, err := s.spawner.SpawnWorker(ctx, req.GetSessionId(), req.GetDefinition(), req.GetRole(), req.GetRepo(), req.GetModel(), req.GetInput(), req.GetIdempotencyKey())
	if err != nil {
		return nil, grpcErr(err)
	}
	return &agentfleetv1.SpawnWorkerResponse{ThreadId: id}, nil
}

// WaitForSpawn long-polls one of the character's own spawned runs.
func (s *Server) WaitForSpawn(ctx context.Context, req *agentfleetv1.WaitForSpawnRequest) (*agentfleetv1.WaitForResultResponse, error) {
	if s.spawner == nil {
		return nil, status.Error(codes.Unavailable, "spawning is not wired")
	}
	if _, err := s.granted(ctx, req.GetSessionId(), "wait_for_result"); err != nil {
		return nil, err
	}
	res, err := s.spawner.SpawnResult(ctx, req.GetSessionId(), req.GetThreadId(), time.Duration(req.GetWaitSeconds())*time.Second)
	if err != nil {
		return nil, grpcErr(err)
	}
	return res, nil
}

const (
	maxIssueTitle = 256
	maxIssueBody  = 60000
)

// OpenIssue opens a GitHub issue in one of the definition's owns.repos. The repo check is the grant: the
// provisioner mints a token for whatever repo it is handed.
func (s *Server) OpenIssue(ctx context.Context, req *agentfleetv1.OpenIssueRequest) (*agentfleetv1.OpenIssueResponse, error) {
	if s.createIssue == nil {
		return nil, status.Error(codes.Unavailable, "the provisioner is not configured")
	}
	spec, err := s.granted(ctx, req.GetSessionId(), "open_issue")
	if err != nil {
		return nil, err
	}
	switch {
	case !reviewRepoRe.MatchString(req.GetRepo()):
		return nil, status.Error(codes.InvalidArgument, "repo must be owner/name")
	case req.GetTitle() == "" || utf8.RuneCountInString(req.GetTitle()) > maxIssueTitle || strings.ContainsAny(req.GetTitle(), "\r\n"):
		return nil, status.Errorf(codes.InvalidArgument, "title is required, one line, at most %d characters", maxIssueTitle)
	case utf8.RuneCountInString(req.GetBody()) > maxIssueBody:
		return nil, status.Errorf(codes.InvalidArgument, "the body is over %d characters", maxIssueBody)
	}
	if err := s.mayOpenIssue(ctx, req.GetSessionId(), spec, req.GetRepo()); err != nil {
		return nil, err
	}
	s.noteEffect(ctx, req.GetSessionId(), req.GetIdempotencyKey())
	res, err := s.createIssue(ctx, &agentfleetv1.CreateIssueRequest{Repo: req.GetRepo(), Title: req.GetTitle(), Body: req.GetBody()})
	if err != nil {
		// An Unavailable or a timeout can follow a create that landed, and the sidecar retries Unavailable: report it
		// as Unknown so a possibly-made issue is never opened again by a retry (docs/adr/0084 §4).
		if c := status.Code(err); c == codes.Unavailable || c == codes.DeadlineExceeded {
			return nil, status.Errorf(codes.Unknown, "the issue may have been opened (%s: %s); check the repo before trying again", c, status.Convert(err).Message())
		}
		return nil, err // the provisioner's status as is, like SubmitReview
	}
	return &agentfleetv1.OpenIssueResponse{Url: res.GetUrl()}, nil
}

// mayOpenIssue is open_issue's repo check: a definition's owns.repos, or for a characters row any known, active fleet
// repo (docs/adr/0091 step 6b-2). The provisioner mints a token for whatever repo it is handed, so this is the grant.
func (s *Server) mayOpenIssue(ctx context.Context, sessionID string, spec *definitions.Spec, repo string) error {
	if t, err := s.sessions.Get(ctx, sessionID); err == nil && t.Character != nil && s.repos != nil {
		if r, err := s.repos.Get(ctx, path.Base(repo)); err == nil && r != nil && r.Active &&
			strings.HasSuffix(strings.ToLower(strings.TrimSuffix(r.URL, ".git")), "/"+strings.ToLower(repo)) {
			return nil
		}
		return status.Errorf(codes.PermissionDenied, "%s is not an active fleet repo", repo)
	}
	if spec.Owns == nil || !slices.ContainsFunc(spec.Owns.Repos, func(r string) bool { return strings.EqualFold(r, repo) }) {
		return status.Errorf(codes.PermissionDenied, "this definition does not own %s", repo)
	}
	return nil
}

const maxForgeComment = 60000

// forgeGrant checks the grant and the repo shape common to the three forge tools.
func (s *Server) forgeGrant(ctx context.Context, sessionID, tool, repo string) error {
	if s.forgeProse == nil {
		return status.Error(codes.Unavailable, "the provisioner is not configured")
	}
	if _, err := s.granted(ctx, sessionID, tool); err != nil {
		return err
	}
	if !reviewRepoRe.MatchString(repo) {
		return status.Error(codes.InvalidArgument, "repo must be owner/name")
	}
	return nil
}

// ForgeList lists a repo's issues or pulls. The provisioner withholds every untrusted author's title.
func (s *Server) ForgeList(ctx context.Context, req *agentfleetv1.ForgeListRequest) (*agentfleetv1.ListForgeItemsResponse, error) {
	if err := s.forgeGrant(ctx, req.GetSessionId(), "forge_list", req.GetRepo()); err != nil {
		return nil, err
	}
	state := req.GetState()
	if state == "" {
		state = "open"
	}
	return s.forgeProse.ListForgeItems(ctx, &agentfleetv1.ListForgeItemsRequest{Repo: req.GetRepo(), Kind: req.GetKind(), State: state})
}

// ForgeRead reads one issue or PR with its comments, every untrusted author's prose withheld by the provisioner.
func (s *Server) ForgeRead(ctx context.Context, req *agentfleetv1.ForgeReadRequest) (*agentfleetv1.ReadForgeItemResponse, error) {
	if err := s.forgeGrant(ctx, req.GetSessionId(), "forge_read", req.GetRepo()); err != nil {
		return nil, err
	}
	if req.GetNumber() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "number is required")
	}
	return s.forgeProse.ReadForgeItem(ctx, &agentfleetv1.ReadForgeItemRequest{Repo: req.GetRepo(), Kind: req.GetKind(), Number: req.GetNumber()})
}

// ForgeCI relays one CI question. The provisioner builds the URL and withholds a person's text.
func (s *Server) ForgeCI(ctx context.Context, req *agentfleetv1.ForgeCIRequest) (*agentfleetv1.ReadForgeCIResponse, error) {
	if err := s.forgeGrant(ctx, req.GetSessionId(), "forge_ci", req.GetRepo()); err != nil {
		return nil, err
	}
	return s.forgeProse.ReadForgeCI(ctx, &agentfleetv1.ReadForgeCIRequest{Repo: req.GetRepo(), Kind: req.GetKind(), Ref: req.GetRef()})
}

// ForgeComment comments on an issue or PR; the provisioner refuses one whose author is not trusted.
func (s *Server) ForgeComment(ctx context.Context, req *agentfleetv1.ForgeCommentRequest) (*agentfleetv1.CommentForgeItemResponse, error) {
	if err := s.forgeGrant(ctx, req.GetSessionId(), "forge_comment", req.GetRepo()); err != nil {
		return nil, err
	}
	switch {
	case req.GetNumber() <= 0:
		return nil, status.Error(codes.InvalidArgument, "number is required")
	case req.GetBody() == "" || utf8.RuneCountInString(req.GetBody()) > maxForgeComment:
		return nil, status.Errorf(codes.InvalidArgument, "body is required, at most %d characters", maxForgeComment)
	}
	s.noteEffect(ctx, req.GetSessionId(), req.GetIdempotencyKey())
	res, err := s.forgeProse.CommentForgeItem(ctx, &agentfleetv1.CommentForgeItemRequest{Repo: req.GetRepo(), Number: req.GetNumber(), Body: req.GetBody()})
	if err != nil {
		if c := status.Code(err); c == codes.Unavailable || c == codes.DeadlineExceeded {
			return nil, status.Errorf(codes.Unknown, "the comment may have been posted (%s: %s); check the thread before trying again", c, status.Convert(err).Message())
		}
		return nil, err
	}
	return res, nil
}

// callerSession is the lease-verified session of a call whose request names none (the authenticator checked
// x-fleet-session-id against the lease before the handler ran), "" for the provisioner.
func callerSession(ctx context.Context) string {
	md, _ := metadata.FromIncomingContext(ctx)
	return first(md, mdSessionID)
}

// roleLogJob is the off-cluster Loki job (Forgejo Actions task logs) a role session may read through view_logs.
// Its streams carry repo ("owner/name") and actions_task labels (infra-bootstrap ADR-0090). A role reads only its
// own repo's, by a run's head sha, and only runs the provisioner's trust rule shows (roleCILogs).
const roleLogJob = "forgejo-actions"

// ciUntrusted is the trigger_user the provisioner shows for a run it does not trust (provisioner forge.Untrusted).
const ciUntrusted = "untrusted"

// ciJobTimeout bounds how long after its creation a run's job can still write log lines (Forgejo's default job
// timeout is 3h; this leaves room for queueing).
const ciJobTimeout = 6 * time.Hour

// maxCITasks bounds the tasks (jobs) one sha read returns.
const maxCITasks = 8

// sessionRepo is the session's repo as "owner/name", the form of Loki's repo label.
func (s *Server) sessionRepo(ctx context.Context, t *sessions.Session) (string, error) {
	if reviewRepoRe.MatchString(t.Repo) {
		return t.Repo, nil
	}
	if s.repos != nil {
		if r, err := s.repos.Get(ctx, t.Repo); err == nil && r != nil {
			p := strings.Split(strings.TrimSuffix(strings.TrimSuffix(r.URL, "/"), ".git"), "/")
			if n := len(p); n >= 2 && reviewRepoRe.MatchString(p[n-2]+"/"+p[n-1]) {
				return p[n-2] + "/" + p[n-1], nil
			}
		}
	}
	return "", status.Errorf(codes.FailedPrecondition, "cannot resolve the owner of repo %q", t.Repo)
}

// roleCILogs is a role session's CI log read: the logs of every job of the runs of its own repo at head sha,
// when every such run is one forge_ci shows as trusted, inside the runs' lifetime (ciWindow). A job log is text a
// fork PR's job can write, so a run the provisioner withholds is never read, and neither is a window in which one
// ran. ponytail: the run list is the newest 30 only, and a trusted job could itself print another job's text.
func (s *Server) roleCILogs(ctx context.Context, t *sessions.Session, sha string, start, end time.Time, limit int) (string, error) {
	if !headSHARe.MatchString(sha) {
		return "", status.Error(codes.InvalidArgument, "a role reads CI logs by actions_task = the 40-hex head sha of a run forge_ci lists")
	}
	if s.forgeProse == nil {
		return "", status.Error(codes.Unavailable, "the provisioner is not configured")
	}
	repo, err := s.sessionRepo(ctx, t)
	if err != nil {
		return "", err
	}
	res, err := s.forgeProse.ReadForgeCI(ctx, &agentfleetv1.ReadForgeCIRequest{Repo: repo, Kind: "runs"})
	if err != nil {
		return "", err
	}
	start, end, err = ciWindow(res.GetRuns(), sha, start, end)
	if err != nil {
		return "", err
	}
	if !start.Before(end) {
		return "No CI log lines for that sha in the window (the log is read only within the run's lifetime).", nil
	}
	hits, err := s.loki.Query(ctx, lokiclient.QueryRequest{Job: roleLogJob, Repo: repo, Contains: sha, Start: start, End: end, Limit: 1000})
	if err != nil {
		return "", fmt.Errorf("query Loki: %w", err)
	}
	var tasks []string
	for _, e := range hits {
		if e.ActionsTask != "" && !slices.Contains(tasks, e.ActionsTask) {
			tasks = append(tasks, e.ActionsTask)
		}
	}
	if len(tasks) == 0 {
		return "No CI log lines for that sha in the window (widen duration or start_time; a job that did not check out is not found).", nil
	}
	slices.SortFunc(tasks, func(a, b string) int { // task ids are digits: order by number, not text
		if len(a) != len(b) {
			return len(a) - len(b)
		}
		return strings.Compare(a, b)
	})
	if len(tasks) > maxCITasks {
		tasks = tasks[:maxCITasks]
	}
	var b strings.Builder
	for _, task := range tasks {
		entries, err := s.loki.Query(ctx, lokiclient.QueryRequest{Job: roleLogJob, Repo: repo, ActionsTask: task, Start: start, End: end, Limit: limit})
		if err != nil {
			return "", fmt.Errorf("query Loki: %w", err)
		}
		fmt.Fprintf(&b, "== CI task %s ==\n%s\n", task, formatLogsForAgent(entries))
	}
	return b.String(), nil
}

// scopeLogs is ViewLogs' rule for a definition session (docs/adr/0084 §6): it needs the view_logs grant, and the
// namespace must be named and on cluster.logNamespaces, or a job (no namespace) on cluster.logJobs (ADR-0087
// amends §6). A repo session or the provisioner is unchanged.
func (s *Server) scopeLogs(ctx context.Context, namespace, job string) error {
	sid := callerSession(ctx)
	var t *sessions.Session
	if sid != "" {
		var err error
		if t, err = s.sessions.Get(ctx, sid); err != nil {
			return status.Errorf(codes.NotFound, "session %s: %v", sid, err)
		}
	}
	// An off-cluster job is a definition session's grant alone: a repo session or the provisioner has none.
	if job != "" && (t == nil || !t.HasSpec()) {
		return status.Error(codes.PermissionDenied, "only a definition session may read a log job")
	}
	if t == nil || !t.HasSpec() {
		return nil
	}
	// A role session has no cluster.logNamespaces, so granted() below leaves it no namespace to read (ADR-0091 step 11).
	spec, err := s.granted(ctx, sid, "view_logs")
	if err != nil {
		return err
	}
	// A role session carries no cluster list (ADR-0091 ruling 8: RBAC is the list), so the one job it reads is the
	// CI log, by the same rules as a listed job: no namespace, and ViewLogs still needs the task id.
	if job != "" && t.Role != nil && namespace == "" && job == roleLogJob {
		return nil
	}
	if job != "" {
		if namespace != "" || spec.Cluster == nil || !slices.Contains(spec.Cluster.LogJobs, job) {
			return status.Errorf(codes.PermissionDenied, "job %q is not on this definition's cluster.logJobs (a job takes no namespace)", job)
		}
		return nil
	}
	if spec.Cluster == nil || !slices.Contains(spec.Cluster.LogNamespaces, namespace) {
		return status.Errorf(codes.PermissionDenied, "namespace %q is not on this definition's cluster.logNamespaces", namespace)
	}
	return nil
}

// Speak is a character's line for the owner's browser (docs/adr/0084 §7), granted per definition through the speak
// tool. It is an effect (C) with no store: a line spoken with nobody watching is dropped, and delivered says so.
func (s *Server) Speak(ctx context.Context, req *agentfleetv1.SpeakRequest) (*agentfleetv1.SpeakResponse, error) {
	if s.speaker == nil {
		return nil, status.Error(codes.Unavailable, "the game channel is not wired")
	}
	if _, err := s.granted(ctx, req.GetSessionId(), "speak"); err != nil {
		return nil, err
	}
	// No noteEffect: a line is live-only and a replayed key is dropped by the hub, so a crash replaying the turn is
	// harmless, and a cosmetic line must not close the owner's turn with a crash result (docs/adr/0084 §4).
	delivered, err := s.speaker.Speak(ctx, req.GetSessionId(), req.GetText(), req.GetFace(), req.GetIdempotencyKey())
	if err != nil {
		return nil, grpcErr(err)
	}
	return &agentfleetv1.SpeakResponse{Delivered: delivered}, nil
}

// AuthorizeKubeRead answers the sidecar's kubectl_read (ADR-0086 §2). The interceptor has already required B in the
// stored set; here the pinned definition must grant cluster.read. The call is noted as an effect of the turn.
func (s *Server) AuthorizeKubeRead(ctx context.Context, req *agentfleetv1.AuthorizeKubeReadRequest) (*agentfleetv1.AuthorizeKubeReadResponse, error) {
	t, err := s.sessions.Get(ctx, req.GetSessionId())
	if errors.Is(err, sessions.ErrNotFound) {
		return nil, status.Error(codes.NotFound, "session not found")
	}
	if err != nil {
		return nil, fmt.Errorf("AuthorizeKubeRead: %w", err)
	}
	if !t.HasSpec() || t.ArchivedAt != nil {
		return nil, status.Error(codes.PermissionDenied, "only an open definition or role session may read the cluster")
	}
	if !sessions.HoldsTrust(t.TrustSet, "B") {
		return nil, errkeys.Status(codes.PermissionDenied, errkeys.KeyRuleOfTwo,
			"kubectl_read needs B, outside this session's trust set "+t.TrustSet+" (docs/adr/0086): ask the owner through a decision card")
	}
	if t.Role != nil {
		// Cluster reads for a role come with ADR-0091 step 11, not before.
		return nil, status.Error(codes.PermissionDenied, "a role session does not grant cluster.read yet")
	}
	raw, _, err := s.sessions.PinnedEffective(ctx, req.GetSessionId())
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "definition of %s: %v", req.GetSessionId(), err)
	}
	var eff definitions.Spec
	if err := json.Unmarshal(raw, &eff); err != nil {
		return nil, fmt.Errorf("definition spec of %s: %w", req.GetSessionId(), err)
	}
	if eff.Cluster == nil || !eff.Cluster.Read {
		return nil, status.Error(codes.PermissionDenied, "this definition does not grant cluster.read")
	}
	s.noteEffect(ctx, req.GetSessionId(), req.GetIdempotencyKey())
	return &agentfleetv1.AuthorizeKubeReadResponse{}, nil
}

const (
	maxMetricsQuery    = 2000 // characters of PromQL
	maxMetricsRange    = 24 * time.Hour
	defaultMetricsStep = time.Minute
	minMetricsStep     = 15 * time.Second
	maxMetricsPoints   = 500 // per series, endpoints included: a coarser step is chosen rather than a refusal
	metricsTimeout     = 10 * time.Second
)

// QueryMetrics is a read-only PromQL instant or range query over core's promclient (docs/adr/0084 §6), tagged B.
// It is a named exception to "no passthrough RPC": the egress lock blocks a definition pod from Prometheus. Prometheus
// is only ever read (GET /api/v1/query*), and the range and step arguments are bounded here. The query text is not: PromQL can widen its own window
// (x[90d]), so the cost ceiling is the 10s timeout here, the promclient body cap and Prometheus' own limits.
func (s *Server) QueryMetrics(ctx context.Context, req *agentfleetv1.CoreQueryMetricsRequest) (*agentfleetv1.CoreQueryMetricsResponse, error) {
	if s.metrics == nil {
		return nil, status.Error(codes.Unavailable, "metrics are not wired")
	}
	if _, err := s.granted(ctx, req.GetSessionId(), "query_metrics"); err != nil {
		return nil, err
	}
	q := req.GetQuery()
	if strings.TrimSpace(q) == "" || utf8.RuneCountInString(q) > maxMetricsQuery {
		return nil, status.Errorf(codes.InvalidArgument, "query is required, at most %d characters", maxMetricsQuery)
	}
	ctx, cancel := context.WithTimeout(ctx, metricsTimeout)
	defer cancel()
	var data json.RawMessage
	var err error
	if req.GetStart() == "" {
		data, err = s.metrics.Query(ctx, q)
	} else {
		start, e1 := time.Parse(time.RFC3339, req.GetStart())
		end := time.Now()
		var e2 error
		if v := req.GetEnd(); v != "" {
			end, e2 = time.Parse(time.RFC3339, v)
		}
		if e1 != nil || e2 != nil {
			return nil, status.Error(codes.InvalidArgument, "start and end must be RFC3339")
		}
		if !end.After(start) || end.Sub(start) > maxMetricsRange {
			return nil, status.Errorf(codes.InvalidArgument, "end must be after start, at most %s apart", maxMetricsRange)
		}
		step := time.Duration(req.GetStepSeconds()) * time.Second
		if step <= 0 {
			step = defaultMetricsStep
		}
		step = max(step, minMetricsStep, end.Sub(start)/(maxMetricsPoints-1))
		data, err = s.metrics.QueryRange(ctx, q, start, end, step)
	}
	if err != nil {
		var qe *promclient.QueryError
		switch {
		case errors.As(err, &qe):
			// Prometheus' own reason (a parse error) is the useful part, and the query came from the character.
			return nil, status.Error(codes.InvalidArgument, qe.Error())
		case errors.Is(err, promclient.ErrTooLarge):
			return nil, status.Error(codes.InvalidArgument, "the result is too large. Narrow the query: fewer series, a shorter range, an aggregation.")
		}
		slog.Warn("query_metrics failed", "err", err)
		return nil, status.Error(codes.Unavailable, "metrics are unavailable right now")
	}
	return &agentfleetv1.CoreQueryMetricsResponse{ResultJson: string(data)}, nil
}

// ListResponderCards stays only while the RPC is in the proto (ADR-0091 step 6e deleted the responders): it always
// answers Unavailable. ponytail: delete it with the RPC in the proto change that follows the #525 two-deploy order.
func (s *Server) ListResponderCards(context.Context, *agentfleetv1.ListResponderCardsRequest) (*agentfleetv1.ListResponderCardsResponse, error) {
	return nil, status.Error(codes.Unavailable, "responder cards are gone (ADR-0091 step 6e)")
}

// parseCreated reads a run's created field: RFC3339, or unix seconds.
func parseCreated(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("run created %q: unreadable", s)
	}
	return time.Unix(n, 0), nil
}

// ciWindow clamps the requested [start,end] to the lifetime of the runs at sha (earliest created to latest created
// plus ciJobTimeout) and refuses when any run at sha is untrusted, or any untrusted run was created inside that
// window: a line filter on the sha also matches a stranger's job that printed it, so no such job may have run then.
func ciWindow(runs []*agentfleetv1.ForgeCIRun, sha string, start, end time.Time) (time.Time, time.Time, error) {
	var lo, hi time.Time
	seen := 0
	for _, r := range runs {
		if r.GetHeadSha() != sha {
			continue
		}
		if r.GetTriggerUser() == ciUntrusted {
			return start, end, status.Errorf(codes.PermissionDenied, "a run at %s is not trusted (its log may hold a stranger's text): its CI log is not shown", sha)
		}
		c, err := parseCreated(r.GetCreated())
		if err != nil {
			return start, end, status.Error(codes.FailedPrecondition, err.Error())
		}
		if seen == 0 || c.Before(lo) {
			lo = c
		}
		if seen == 0 || c.After(hi) {
			hi = c
		}
		seen++
	}
	if seen == 0 {
		return start, end, status.Errorf(codes.NotFound, "no run at %s among forge_ci's newest runs", sha)
	}
	hi = hi.Add(ciJobTimeout)
	// A run started up to one job timeout before lo can still be writing inside the window.
	from := lo.Add(-ciJobTimeout)
	for _, r := range runs {
		if r.GetTriggerUser() != ciUntrusted {
			continue
		}
		c, err := parseCreated(r.GetCreated())
		if err != nil || (!c.Before(from) && !c.After(hi)) {
			return start, end, status.Errorf(codes.PermissionDenied, "an untrusted run was created while the runs at %s were live: its CI log is not shown", sha)
		}
	}
	if start.Before(lo) {
		start = lo
	}
	if end.After(hi) {
		end = hi
	}
	return start, end, nil
}
