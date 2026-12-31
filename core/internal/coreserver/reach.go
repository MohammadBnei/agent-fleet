package coreserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/MohammadBnei/agent-fleet/core/internal/lokiclient"
	"github.com/MohammadBnei/agent-fleet/core/internal/promclient"
	"github.com/MohammadBnei/agent-fleet/core/internal/roles"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// A standing character's reach (docs/adr/0084 §6). Every method here is granted per definition through
// sidecarTools and acts for the character's own session, on the lease.

// Spawner is agentsvc.Server's spawn half.
type Spawner interface {
	SpawnWorker(ctx context.Context, characterID, role, repo, model, input, key string) (string, error)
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

// mayReach is the one answer to whether this session may call tool: its own pinned preset when it has one, and the
// console preset (roles.ConsoleTools) when it has none. Session kind is not an input — a session is refused for what
// it was not offered, never for what it is (docs/adr/0091 §1). Nothing about the pod changes: a session with no
// preset keeps its full built-in surface, so this is authority only, never shape.
func (s *Server) mayReach(ctx context.Context, sessionID, tool string) error {
	t, err := s.sessions.Get(ctx, sessionID)
	if err != nil {
		return status.Errorf(codes.NotFound, "session %s: %v", sessionID, err)
	}
	if t.ArchivedAt != nil {
		return status.Error(codes.PermissionDenied, "this session is archived")
	}
	if !t.HasSpec() {
		if !slices.Contains(roles.ConsoleTools, tool) {
			return status.Errorf(codes.PermissionDenied, "a session with no preset is not offered %s", tool)
		}
		return nil
	}
	spec, _, err := s.agentSpecOf(ctx, sessionID)
	if err != nil {
		return err
	}
	if spec == nil || !slices.Contains(spec.GetSidecarTools(), tool) {
		return status.Errorf(codes.PermissionDenied, "this session does not grant %s", tool)
	}
	return nil
}

// grpcErr gives a connect error (agentsvc's) its gRPC status, code for code.
func grpcErr(err error) error {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return status.Error(codes.Code(ce.Code()), ce.Message())
	}
	return err
}

// SpawnWorker starts a run of a role on a repo. The definition field is parsed for one release and refused
// (docs/adr/0091 step 12): no definition spawns now.
func (s *Server) SpawnWorker(ctx context.Context, req *agentfleetv1.SpawnWorkerRequest) (*agentfleetv1.SpawnWorkerResponse, error) {
	if s.spawner == nil {
		return nil, status.Error(codes.Unavailable, "spawning is not wired")
	}
	if err := s.mayReach(ctx, req.GetSessionId(), "spawn_worker"); err != nil {
		return nil, err
	}
	switch {
	case req.GetRole() == "":
		return nil, status.Error(codes.InvalidArgument, "role is required")
	case req.GetRepo() == "":
		return nil, status.Error(codes.InvalidArgument, "a role spawn names its repo")
	}
	if req.GetInput() == "" {
		return nil, status.Error(codes.InvalidArgument, "input is required")
	}
	if req.GetIdempotencyKey() == "" {
		return nil, status.Error(codes.InvalidArgument, "idempotency_key is required")
	}
	s.noteEffect(ctx, req.GetSessionId(), req.GetIdempotencyKey())
	id, err := s.spawner.SpawnWorker(ctx, req.GetSessionId(), req.GetRole(), req.GetRepo(), req.GetModel(), req.GetInput(), req.GetIdempotencyKey())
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
	if err := s.mayReach(ctx, req.GetSessionId(), "wait_for_result"); err != nil {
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

// OpenIssue opens an issue in an active fleet repo, for a character. The repo check is the grant: the provisioner mints
// a token for whatever repo it is handed.
func (s *Server) OpenIssue(ctx context.Context, req *agentfleetv1.OpenIssueRequest) (*agentfleetv1.OpenIssueResponse, error) {
	if s.createIssue == nil {
		return nil, status.Error(codes.Unavailable, "the provisioner is not configured")
	}
	if err := s.mayReach(ctx, req.GetSessionId(), "open_issue"); err != nil {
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
	if err := s.mayOpenIssue(ctx, req.GetSessionId(), req.GetRepo()); err != nil {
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

// mayOpenIssue is open_issue's repo check, and the resource check is the grant: the provisioner mints a token for
// whatever repo it is handed. A characters row files in any active fleet repo (docs/adr/0091 step 6b-2); any other
// session only in its own, since open_issue is in the registry for every preset and a handler that refuses what the
// registry offers is the fiction this replaced (docs/adr/0091 §1).
func (s *Server) mayOpenIssue(ctx context.Context, sessionID, repo string) error {
	t, err := s.sessions.Get(ctx, sessionID)
	if err != nil {
		return status.Errorf(codes.NotFound, "session %s: %v", sessionID, err)
	}
	if s.repos == nil {
		return status.Error(codes.Unavailable, "the repos are not wired")
	}
	r, err := s.repos.Get(ctx, path.Base(repo))
	if err != nil || r == nil || !r.Active {
		return status.Errorf(codes.PermissionDenied, "%s is not an active fleet repo", repo)
	}
	// The row's own owner/name is the repo the provisioner will be handed: the request string never decides it.
	if got := repoOfURL(r.URL); !strings.EqualFold(got, repo) {
		return status.Errorf(codes.PermissionDenied, "%s is not the repo the %s row names", repo, path.Base(repo))
	}
	if t.Character != nil {
		return nil
	}
	own, err := s.sessionRepo(ctx, t)
	if err != nil {
		return err
	}
	if own != repo {
		return status.Errorf(codes.PermissionDenied, "this session opens issues in %s, not %s", own, repo)
	}
	return nil
}

const maxForgeComment = 60000

// forgeGrant checks the grant and the repo shape common to the three forge tools.
func (s *Server) forgeGrant(ctx context.Context, sessionID, tool, repo string) error {
	if s.forgeProse == nil {
		return status.Error(codes.Unavailable, "the provisioner is not configured")
	}
	if err := s.mayReach(ctx, sessionID, tool); err != nil {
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

// roleLogJob is the off-cluster Loki job (Forgejo Actions task logs) a session may read through view_logs.
// Its streams carry repo ("owner/name") and actions_task labels (infra-bootstrap ADR-0090). The read is by a run's
// head sha, for the repo the request names or the session's own, and only runs the provisioner's trust rule shows
// (ciLogs).
const roleLogJob = "forgejo-actions"

// ciUntrusted is the trigger_user the provisioner shows for a run it does not trust (provisioner forge.Untrusted).
const ciUntrusted = "untrusted"

// ciJobTimeout bounds how long after its creation a run's job can still write log lines (Forgejo's default job
// timeout is 3h; this leaves room for queueing).
const ciJobTimeout = 6 * time.Hour

// maxCITasks bounds the tasks (jobs) one sha read returns.
const maxCITasks = 8

// repoOfURL is the "owner/name" a repo row's URL names, "" when it names none. The provisioner is handed a repo
// string and creates there, so a check that trusts the request string rather than the row's own URL is not a check.
func repoOfURL(url string) string {
	p := strings.Split(strings.TrimSuffix(strings.TrimSuffix(url, "/"), ".git"), "/")
	if n := len(p); n >= 2 && reviewRepoRe.MatchString(p[n-2]+"/"+p[n-1]) {
		return p[n-2] + "/" + p[n-1]
	}
	return ""
}

// sessionRepo is the session's repo as "owner/name", the form of Loki's repo label.
func (s *Server) sessionRepo(ctx context.Context, t *sessions.Session) (string, error) {
	if reviewRepoRe.MatchString(t.Repo) {
		return t.Repo, nil
	}
	if s.repos != nil {
		if r, err := s.repos.Get(ctx, t.Repo); err == nil && r != nil {
			if got := repoOfURL(r.URL); got != "" {
				return got, nil
			}
		}
	}
	return "", status.Errorf(codes.FailedPrecondition, "cannot resolve the owner of repo %q", t.Repo)
}

// ciLogs is a session's CI log read: the logs of every job of the runs of one repo at head sha, when every such run
// is one forge_ci shows as trusted, inside the runs' lifetime (ciWindow). The repo is the one the request names, or
// the session's own when it names none. A job log is text a fork PR's job can write, so a run the provisioner
// withholds is never read, and neither is a window in which one ran. ponytail: the run list is the newest 30 only,
// and a trusted job could itself print another job's text.
// It returns the text the model reads (a line cut at lineMax) and, when a line was cut, the same with whole lines.
func (s *Server) ciLogs(ctx context.Context, t *sessions.Session, repo, sha string, start, end time.Time, limit, lineMax int) (text, whole string, err error) {
	if !headSHARe.MatchString(sha) {
		return "", "", status.Error(codes.InvalidArgument, "a CI log is read by actions_task = the 40-hex head sha of a run forge_ci lists")
	}
	if s.forgeProse == nil {
		return "", "", status.Error(codes.Unavailable, "the provisioner is not configured")
	}
	// The repo the request names when it names one — a session reads another fleet repo's CI log, the reach forge_ci
	// already has — else the session's own.
	switch {
	case repo == "":
		if repo, err = s.sessionRepo(ctx, t); err != nil {
			return "", "", err
		}
	case !reviewRepoRe.MatchString(repo):
		return "", "", status.Error(codes.InvalidArgument, "repo must be owner/name")
	}
	res, err := s.forgeProse.ReadForgeCI(ctx, &agentfleetv1.ReadForgeCIRequest{Repo: repo, Kind: "runs"})
	if err != nil {
		return "", "", err
	}
	start, end, err = ciWindow(res.GetRuns(), sha, start, end)
	if err != nil {
		return "", "", err
	}
	if !start.Before(end) {
		return "No CI log lines for that sha in the window (the log is read only within the run's lifetime).", "", nil
	}
	hits, err := s.loki.Query(ctx, lokiclient.QueryRequest{Job: roleLogJob, Repo: repo, Contains: sha, Start: start, End: end, Limit: 1000})
	if err != nil {
		return "", "", fmt.Errorf("query Loki: %w", err)
	}
	var tasks []string
	for _, e := range hits {
		if e.ActionsTask != "" && !slices.Contains(tasks, e.ActionsTask) {
			tasks = append(tasks, e.ActionsTask)
		}
	}
	if len(tasks) == 0 {
		return "No CI log lines for that sha in the window (widen duration or start_time; a job that did not check out is not found).", "", nil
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
	var blocks []logBlock
	for _, task := range tasks {
		entries, err := s.loki.Query(ctx, lokiclient.QueryRequest{Job: roleLogJob, Repo: repo, ActionsTask: task, Start: start, End: end, Limit: limit})
		if err != nil {
			return "", "", fmt.Errorf("query Loki: %w", err)
		}
		blocks = append(blocks, logBlock{head: fmt.Sprintf("== CI task %s ==\n", task), tail: "\n", entries: entries})
	}
	text, whole = viewLogsText(blocks, lineMax >= wholeLineMax)
	return text, whole, nil
}

// scopeLogs is ViewLogs' rule for a session: it needs the view_logs grant. The voice, which writes nothing, reads
// every log Loki holds (voice true: voiceLogs). Any other session reads only the CI log (job forgejo-actions, no
// namespace; ViewLogs still needs the head sha): a namespace's logs are read with kubectl and its RBAC (ADR-0091
// ruling 8: cluster.logNamespaces and logJobs are gone). A definition session reads no job at all, and the
// provisioner, which has no session, none either.
func (s *Server) scopeLogs(ctx context.Context, namespace, job string) (voice bool, err error) {
	sid := callerSession(ctx)
	var t *sessions.Session
	if sid != "" {
		var err error
		if t, err = s.sessions.Get(ctx, sid); err != nil {
			return false, status.Errorf(codes.NotFound, "session %s: %v", sid, err)
		}
	}
	if t == nil {
		// No session at all (the provisioner's token): no job, and nothing to scope one to.
		if job != "" {
			return false, status.Error(codes.PermissionDenied, "a job log is read by a session, scoped to its own repo")
		}
		return false, nil
	}
	if !t.HasSpec() {
		// A session with no preset reads any component's log, as it always could, and its own repo's CI log
		// (ciLogs, chosen in ViewLogs): the CI job is the one job it may name. Any other job is a preset
		// session's, and a namespace's logs are read with kubectl and its RBAC (ADR-0091 ruling 8).
		if job != "" && job != roleLogJob {
			return false, status.Errorf(codes.PermissionDenied, "a job log is read only as %s", roleLogJob)
		}
		return false, nil
	}
	if err := s.mayReach(ctx, sid, "view_logs"); err != nil {
		return false, err
	}
	if t.Role != nil && *t.Role == roles.Voice {
		return true, nil
	}
	if t.Role != nil && job == roleLogJob { // the job query takes no namespace, so one given beside it changes nothing
		return false, nil
	}
	return false, status.Error(codes.PermissionDenied, "view_logs reads only the CI log (job forgejo-actions); logs are not available to a definition session")
}

const (
	maxVoiceLabels = 8
	maxVoiceValue  = 512
	maxListed      = 300
	// maxVoiceText bounds the answer's text, under the sidecar's 15000-byte cut: what does not fit is the oldest rows, and
	// the answer says how many.
	maxVoiceText = 14000
)

// voiceTimeout bounds the whole of a voice read: the query and the calls that say why it came back empty.
var voiceTimeout = 25 * time.Second

// voiceText is what a voice read answers: every line raw (a JSON line with no msg too), newest first, each with its time,
// level and source, cut at 500 characters (4000 with full) and the whole of it capped at maxVoiceText; when rows do not
// fit it says how many of the oldest were left out, and when the read reached its limit that more may exist. whole is the
// twin with lines cut at 4000, when a line was cut, counted and closed by its own rows.
func voiceText(entries []lokiclient.LogEntry, limit int, full bool) (text, whole string) {
	rows := make([]lokiclient.LogEntry, 0, len(entries))
	for _, e := range entries {
		if strings.TrimSpace(e.Line) != "" {
			rows = append(rows, e)
		}
	}
	if len(rows) == 0 {
		return "No logs found.", ""
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Timestamp.After(rows[j].Timestamp) })
	// render is the answer with lines cut at lineMax and at most maxBytes of rows; the cut count is of the lines shown.
	render := func(lineMax, maxBytes int) (answer string, cut int) {
		var b strings.Builder
		shown := 0
		for _, e := range rows {
			line := strings.TrimSpace(e.Line)
			cutHere := false
			if r := []rune(line); len(r) > lineMax {
				line, cutHere = string(r[:lineMax-1])+"…", true
			}
			level := cmp.Or(strings.ToLower(e.Level), strings.ToLower(e.StreamLevel), "-")
			row := fmt.Sprintf("%s %-5s [%s] %s\n", e.Timestamp.Format("01-02 15:04:05"), level, e.Source, line)
			if b.Len()+len(row) > maxBytes {
				break
			}
			b.WriteString(row)
			shown++
			if cutHere {
				cut++
			}
		}
		tail := ""
		if left := len(rows) - shown; left > 0 {
			tail = fmt.Sprintf("[%d older rows left out: narrow the window, the labels or the word]\n", left)
		}
		if len(entries) >= limit {
			tail += fmt.Sprintf("[limit of %d rows reached: older lines may exist; raise limit, narrow the window or the word]\n", limit)
		}
		return fmt.Sprintf("%d entries\n", shown) + b.String() + tail, cut
	}
	body, cut := render(logLineMax(full), maxVoiceText)
	text = cutNotice(cut, logLineMax(full)) + body
	if cut > 0 && !full {
		all, _ := render(wholeLineMax, maxWholeText)
		whole = capWhole(all)
	}
	return text, whole
}

// voiceLogs is the voice's view_logs: any log Loki holds, named by exact stream labels (namespace, app, pod, container,
// job, host, unit, repo, actions_task, ...), by time and by a word the line contains; or, with list, the values of a
// label, so it finds what exists instead of guessing. Nothing here is the voice's to write, so nothing is withheld: not
// another namespace, not a machine, not the CI log of any repo, and not the guard ciLogs puts on a fork's job (it
// keeps a stranger's text from a role that can push, merge or spawn; the voice only reads, and what it proposes waits
// for the owner's yes). Every value goes into the query quoted (lokiclient.Selector), and a name must be a label name.
func (s *Server) voiceLogs(ctx context.Context, req *agentfleetv1.ViewLogsRequest) (*agentfleetv1.ViewLogsResponse, error) {
	if req.GetComponent() != "" {
		return nil, status.Error(codes.InvalidArgument, "name the logs by labels (namespace, app, pod, container, job, host, unit, repo, actions_task), not component; list=<label> shows which exist")
	}
	if headSHARe.MatchString(req.GetActionsTask()) {
		return nil, status.Error(codes.InvalidArgument, "actions_task is a task id (digits): a head sha is found with labels {repo} and contains=<sha>, and list=actions_task shows the task ids")
	}
	start, end, err := logWindow(req)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	ctx, cancel := context.WithTimeout(ctx, voiceTimeout) // the read and every call that explains an empty one
	defer cancel()
	labels := map[string]string{}
	set := func(k, v string) error {
		switch {
		case v == "":
			return nil
		case !lokiclient.ValidLabel(k):
			return status.Errorf(codes.InvalidArgument, "%q is not a label name", k)
		case len(v) > maxVoiceValue:
			return status.Errorf(codes.InvalidArgument, "the value of %s is over %d bytes", k, maxVoiceValue)
		case labels[k] != "" && labels[k] != v:
			return status.Errorf(codes.InvalidArgument, "label %s is given twice with different values", k)
		}
		labels[k] = v
		return nil
	}
	for k, v := range map[string]string{"namespace": req.GetNamespace(), "app": req.GetAppName(), "job": req.GetJob(), "actions_task": req.GetActionsTask()} {
		if err := set(k, v); err != nil {
			return nil, err
		}
	}
	for k, v := range req.GetLabels() {
		if err := set(k, v); err != nil {
			return nil, err
		}
	}
	if len(labels) > maxVoiceLabels || len(req.GetContains()) > maxVoiceValue {
		return nil, status.Errorf(codes.InvalidArgument, "at most %d labels, and a word of at most %d bytes", maxVoiceLabels, maxVoiceValue)
	}
	if name := req.GetList(); name != "" {
		text, err := s.listLabel(ctx, name, labels, start, end)
		return &agentfleetv1.ViewLogsResponse{LogsText: text}, err
	}
	if len(labels) == 0 {
		return nil, status.Error(codes.InvalidArgument, "give at least one label (list=namespace, list=job, list=host show what exists)")
	}
	limit := min(max(int(req.GetLimit()), 0), 1000)
	if limit == 0 {
		limit = 50
	}
	entries, err := s.loki.Query(ctx, lokiclient.QueryRequest{Labels: labels, Contains: req.GetContains(), Level: req.GetLevel(), Start: start, End: end, Limit: limit})
	if err != nil {
		return nil, fmt.Errorf("query Loki: %w", err)
	}
	text, whole := voiceText(entries, limit, req.GetFull())
	if text == "No logs found." {
		text = s.whyEmpty(ctx, labels, "", req, start, end)
	}
	return &agentfleetv1.ViewLogsResponse{LogsText: text, FullText: whole}, nil
}

// listLabel answers list: the label names ("labels") or the values of one label, in the streams the labels select.
func (s *Server) listLabel(ctx context.Context, name string, labels map[string]string, start, end time.Time) (string, error) {
	query := name
	if name == "labels" {
		query = ""
	} else if !lokiclient.ValidLabel(name) {
		return "", status.Errorf(codes.InvalidArgument, "%q is not a label name", name)
	}
	vals, err := s.loki.Labels(ctx, query, labels, start, end)
	if err != nil {
		return "", fmt.Errorf("query Loki: %w", err)
	}
	if len(vals) == 0 {
		return s.whyEmpty(ctx, labels, query, nil, start, end), nil
	}
	slices.Sort(vals)
	shown, size := 0, 0
	for shown < min(len(vals), maxListed) && size+len(vals[shown])+1 <= maxVoiceText {
		size += len(vals[shown]) + 1
		shown++
	}
	more := len(vals) - shown
	out := fmt.Sprintf("%d %s in the window:\n%s\n", len(vals), map[bool]string{true: "label names", false: "values of " + name}[query == ""], strings.Join(vals[:shown], "\n"))
	if more > 0 {
		out += fmt.Sprintf("[%d more left out: add labels to narrow]\n", more)
	}
	return out, nil
}

// whyEmpty is the one line a read with no lines answers, and it says which empty it is: a name Loki has no stream for in
// the window (a label, or the value of one; extra is a label name asked by list), or names that exist while nothing
// matched (the labels together, the word, the level). It answers in one line starting "No logs found", the shape the
// sidecar's records read as empty. A name is known only for the window: Loki forgets a stream with its retention.
func (s *Server) whyEmpty(ctx context.Context, labels map[string]string, extra string, req *agentfleetv1.ViewLogsRequest, start, end time.Time) string {
	couldNot := func(err error) string {
		return fmt.Sprintf("No logs found (could not tell whether the names exist: %v).", err)
	}
	names, err := s.loki.Labels(ctx, "", nil, start, end)
	if err != nil {
		return couldNot(err)
	}
	var gone []string
	check := func(k string) {
		if !slices.Contains(names, k) {
			gone = append(gone, fmt.Sprintf("no label %q (labels in this window: %s)", k, strings.Join(names, ", ")))
		}
	}
	if extra != "" {
		check(extra)
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if !slices.Contains(names, k) {
			check(k)
			continue
		}
		vals, err := s.loki.Labels(ctx, k, nil, start, end)
		if err != nil {
			return couldNot(err)
		}
		if slices.Contains(vals, labels[k]) {
			continue
		}
		var near []string
		for _, v := range vals {
			if len(near) < 8 && (strings.Contains(strings.ToLower(v), strings.ToLower(labels[k])) || strings.Contains(strings.ToLower(labels[k]), strings.ToLower(v))) {
				near = append(near, v)
			}
		}
		gone = append(gone, fmt.Sprintf("no %s=%q (similar: %s)", k, labels[k], strings.Join(near, ", ")))
	}
	if len(gone) > 0 {
		return "No logs found: the name does not exist in this window: " + strings.Join(gone, "; ") + ". list=<label> shows what does."
	}
	if extra != "" {
		return fmt.Sprintf("No logs found: label %s exists, but no stream with those labels carries it in this window.", extra)
	}
	on, err := s.loki.Labels(ctx, "", labels, start, end)
	if err != nil {
		return couldNot(err)
	}
	if len(on) == 0 {
		return "No logs found: each name exists, but no stream carries all these labels together in this window."
	}
	var why []string
	if req.GetContains() != "" {
		why = append(why, "the word")
	}
	if req.GetLevel() != "" {
		why = append(why, "the level (Loki's detected level, which not every old line has)")
	}
	if len(why) == 0 {
		return "No logs found: the stream exists but wrote no line in this window."
	}
	return "No logs found: the stream exists and wrote in this window, but no line matched " + strings.Join(why, " and ") + "."
}

// Speak is a character's line for the owner's browser (docs/adr/0084 §7), granted per definition through the speak
// tool. It is an effect (C) with no store: a line spoken with nobody watching is dropped, and delivered says so.
func (s *Server) Speak(ctx context.Context, req *agentfleetv1.SpeakRequest) (*agentfleetv1.SpeakResponse, error) {
	if s.speaker == nil {
		return nil, status.Error(codes.Unavailable, "the game channel is not wired")
	}
	if err := s.mayReach(ctx, req.GetSessionId(), "speak"); err != nil {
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

// AuthorizeKubeRead is the retired kubectl_read's gate (ADR-0091 step 11c): a session reads the cluster with plain
// kubectl and the fleet-read token. The RPC stays in the proto until its TS regen is possible, so it refuses.
func (s *Server) AuthorizeKubeRead(context.Context, *agentfleetv1.AuthorizeKubeReadRequest) (*agentfleetv1.AuthorizeKubeReadResponse, error) {
	return nil, status.Error(codes.Unimplemented, "kubectl_read is retired: use kubectl")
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
	if err := s.mayReach(ctx, req.GetSessionId(), "query_metrics"); err != nil {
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
