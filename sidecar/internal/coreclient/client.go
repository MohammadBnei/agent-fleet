// Package coreclient is the sidecar's one outbound connection — the single
// upstream channel both the local MCP server (agent-facing) and the local
// plain API (wrapper-facing) funnel through (docs/adr/0020 point 5). A
// sidecar instance only ever serves one task (one pod = one task,
// docs/adr/0019), so every method here is scoped to that task implicitly —
// callers don't pass a taskID, the Client already has it.
package coreclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

type Client struct {
	conn   *grpc.ClientConn
	rpc    agentfleetv1.CoreServiceClient
	taskID string
	// leaseID is this pod's lease. SaveSessionID sends it in the body as
	// well as the metadata: the worker no longer holds a copy
	// (docs/adr/0064).
	leaseID string
	// Quarantine marks every journal row this pod writes quarantined: its
	// session's set holds A (ADR-0086 §5).
	Quarantine bool
	ready      atomic.Bool
	// specSHA is the agent_spec_sha the worker says it applied, registered
	// each time it opens /human-messages (SetAgentSpecSHA) and sent on every
	// StreamHumanMessages and WaitForMessages. Stored here rather than passed
	// per call because the agent's wait_for_messages comes in over MCP, which
	// carries no word from the worker: the worker's own stream is the one
	// place it speaks, and it opens that only after applying the spec, so
	// before then core refuses both (docs/adr/0066 §8). "" for a repo session
	// or an older worker.
	specSHA atomic.Value // string
	// turn is the thread the worker is running a turn for (docs/adr/0084 §4): one at a time per pod, so every
	// call made meanwhile belongs to it. nil outside a standing character's turn.
	turn atomic.Pointer[turnState]
	// standing is set by the first turn named: this is a standing character's pod, so an effect outside a turn
	// has no entry to answer and is refused.
	standing atomic.Bool
}

// turnState is one running turn: its thread, the entry it answers, and how many effect calls it has made.
type turnState struct {
	thread  string
	seq     int64
	ordinal atomic.Int64
}

// SetTurn names the thread and entry the worker's running turn answers, restarting the effect ordinal. An
// empty thread ends the turn.
func (c *Client) SetTurn(thread string, entrySeq int64) {
	if thread == "" {
		c.turn.Store(nil)
		return
	}
	c.standing.Store(true)
	c.turn.Store(&turnState{thread: thread, seq: entrySeq})
}

type threadCtx struct{}

// WithThread files the calls under ctx in thread, whatever turn is running: a result a thread's SDK session
// writes after its deadline belongs to that thread, not to the one running now.
func WithThread(ctx context.Context, thread string) context.Context {
	if thread == "" {
		return ctx
	}
	return context.WithValue(ctx, threadCtx{}, thread)
}

// threadKey is the thread of a call: the one its ctx names, else the running turn's, "" outside one.
func (c *Client) threadKey(ctx context.Context) string {
	if k, ok := ctx.Value(threadCtx{}).(string); ok {
		return k
	}
	if t := c.turn.Load(); t != nil {
		return t.thread
	}
	return ""
}

// effectKey is the idempotency key of an effect method (docs/adr/0084 §4): (session, thread, entry seq, call
// ordinal) inside a standing turn, replacing whatever key the agent chose, since a replayed turn does not
// repeat the agent's keys but does repeat the ordinals. The agent can reach the worker's turn endpoint, so on a
// standing pod an effect outside a turn is refused, and a caller key shaped like ours never passes: the agent
// cannot name an entry as done. A pod that is not standing keeps the caller's key.
func (c *Client) effectKey(key string) (string, error) {
	if strings.HasPrefix(key, "eff:") {
		return "", errors.New("idempotency keys starting with eff: are reserved")
	}
	t := c.turn.Load()
	if t == nil {
		if c.standing.Load() {
			return "", errors.New("no turn is running: an effect needs the entry it answers")
		}
		return key, nil
	}
	return fmt.Sprintf("eff:%s:%s:%d:%d", c.taskID, t.thread, t.seq, t.ordinal.Add(1)), nil
}

func (c *Client) SetAgentSpecSHA(sha string) { c.specSHA.Store(sha) }

func (c *Client) agentSpecSHA() string {
	s, _ := c.specSHA.Load().(string)
	return s
}

// retryServiceConfig bounds-retries transient "produced zero addresses"
// blips (core is a single replica — any restart briefly empties the
// Service's DNS answer) without hanging forever if core is actually down
// for longer than that. Covers both codes the resolver failure has been
// observed to surface as: Unavailable once a connection exists, Canceled
// when it fails before one's ever established (confirmed live).
const retryServiceConfig = `{
	"methodConfig": [{
		"name": [{"service": "agentfleet.v1.CoreService"}],
		"waitForReady": true,
		"retryPolicy": {
			"MaxAttempts": 5,
			"InitialBackoff": "0.5s",
			"MaxBackoff": "5s",
			"BackoffMultiplier": 2.0,
			"RetryableStatusCodes": ["UNAVAILABLE", "CANCELLED"]
		}
	}]
}`

// leaseCredentials attaches this session's identity to every outbound call.
//
// core checks the pair against the sessions table, so a pod can only act as
// the session it was created for, and only while that lease is current — a
// torn-down pod's lease is cleared, and the next warm mints a new one. Before
// this, CoreService authenticated nobody and believed whichever session id was
// in the request body.
//
// The lease is not a bearer token for the whole fleet: it is useless for any
// session but this one, which is what makes leaking it through a pod's own env
// an acceptable risk. The agent can already read every env var in its
// container.
func leaseCredentials(sessionID, leaseID string, thread func(context.Context) string) grpc.DialOption {
	return grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		return invoker(withLease(ctx, sessionID, leaseID, thread(ctx)), method, req, reply, cc, opts...)
	})
}

func leaseStreamCredentials(sessionID, leaseID string, thread func(context.Context) string) grpc.DialOption {
	return grpc.WithChainStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		return streamer(withLease(ctx, sessionID, leaseID, thread(ctx)), desc, cc, method, opts...)
	})
}

// withLease also names the running turn's thread, when there is one (core's mdThread): every transcript
// entry a call appends then lands in it.
func withLease(ctx context.Context, sessionID, leaseID, thread string) context.Context {
	ctx = metadata.AppendToOutgoingContext(ctx,
		"x-fleet-session-id", sessionID,
		"x-fleet-lease-id", leaseID,
	)
	if thread != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "x-fleet-thread", thread)
	}
	return ctx
}

// TaskID is the session this sidecar serves.
func (c *Client) TaskID() string { return c.taskID }

func New(addr, taskID, leaseID string) (*Client, error) {
	c := &Client{taskID: taskID, leaseID: leaseID}
	conn, err := grpc.NewClient(addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultServiceConfig(retryServiceConfig),
		leaseCredentials(taskID, leaseID, c.threadKey),
		leaseStreamCredentials(taskID, leaseID, c.threadKey),
	)
	if err != nil {
		return nil, fmt.Errorf("dial core: %w", err)
	}
	c.conn, c.rpc = conn, agentfleetv1.NewCoreServiceClient(conn)
	return c, nil
}

func (c *Client) Close() error {
	return c.conn.Close()
}

// Ready reports whether WaitReady has ever observed a live connection to
// core. Backs the sidecar's /readyz endpoint, which gates the provisioner's
// StartupProbe on core actually being reachable — not just this process
// being up (grpc.NewClient's dial is lazy, so a bare TCP/process check
// proves nothing about core connectivity).
func (c *Client) Ready() bool {
	return c.ready.Load()
}

// WaitReady blocks until core.conn reaches connectivity.Ready (retrying
// through DNS/dial failures like "produced zero addresses" indefinitely,
// bounded only by ctx) or ctx is done. Uses grpc's own connection-state API
// rather than a synthetic ping RPC — no server-side call, no journal/log
// side effects from the readiness probe itself.
func (c *Client) WaitReady(ctx context.Context) error {
	c.conn.Connect()
	for {
		state := c.conn.GetState()
		if state == connectivity.Ready {
			c.ready.Store(true)
			return nil
		}
		if !c.conn.WaitForStateChange(ctx, state) {
			return ctx.Err()
		}
	}
}

// --- agent-facing (proxied by the local MCP server) ---

func (c *Client) SendMessage(ctx context.Context, from, text string, msgType agentfleetv1.TranscriptEntryType, idempotencyKey string) (int64, error) {
	resp, err := c.rpc.SendMessage(ctx, &agentfleetv1.SendMessageRequest{
		SessionId: c.taskID, From: from, Text: text, Type: msgType, IdempotencyKey: idempotencyKey,
	})
	if err != nil {
		return 0, fmt.Errorf("SendMessage: %w", err)
	}
	return resp.GetSeq(), nil
}

// AppendReplyMessage is SendMessage plus reply-to correlation — the same
// two-method split transcript.Store itself uses, so the many callers that
// don't need correlation aren't forced to pass a meaningless seq.
func (c *Client) AppendReplyMessage(ctx context.Context, from, text string, msgType agentfleetv1.TranscriptEntryType, idempotencyKey string, replyToSeq int64) (int64, error) {
	resp, err := c.rpc.SendMessage(ctx, &agentfleetv1.SendMessageRequest{
		SessionId: c.taskID, From: from, Text: text, Type: msgType,
		IdempotencyKey: idempotencyKey, ReplyToSeq: &replyToSeq,
	})
	if err != nil {
		return 0, fmt.Errorf("AppendReplyMessage: %w", err)
	}
	return resp.GetSeq(), nil
}

func (c *Client) WaitForMessages(ctx context.Context, sinceSeq int64, timeoutMs int32) ([]*agentfleetv1.TranscriptEntry, int64, error) {
	resp, err := c.rpc.WaitForMessages(ctx, &agentfleetv1.ReadTranscriptSinceRequest{
		SessionId: c.taskID, SinceSeq: sinceSeq, TimeoutMs: timeoutMs, AgentSpecSha: c.agentSpecSHA(),
	})
	if err != nil {
		return nil, sinceSeq, fmt.Errorf("WaitForMessages: %w", err)
	}
	return resp.GetEntries(), resp.GetNextSeq(), nil
}

func (c *Client) AskUserQuestion(ctx context.Context, questionsJSON string, timeoutMs int32) (answered bool, answersJSON string, decisionID string, err error) {
	resp, err := c.rpc.AskUserQuestion(ctx, &agentfleetv1.AskUserQuestionRequest{
		SessionId: c.taskID, QuestionsJson: questionsJSON, TimeoutMs: timeoutMs, AgentSpecSha: c.agentSpecSHA(),
	})
	if err != nil {
		return false, "", "", fmt.Errorf("AskUserQuestion: %w", err)
	}
	return resp.GetAnswered(), resp.GetAnswersJson(), resp.GetDecisionId(), nil
}

// RequestE2eEnv and KillE2eEnv are gone with the sandbox (docs/adr/0048 §6).
// Both carried the recipe system on their signatures — startCmd, profile, and
// a whole resolved-recipe response the agent was meant to read back. None of
// it survives, because none of it was ever a question the fleet was better
// placed to answer than the agent sitting in the repo.

// Expose publishes a port from this pod and returns its public URL.
func (c *Client) Expose(ctx context.Context, port int32) (string, error) {
	resp, err := c.rpc.Expose(ctx, &agentfleetv1.ExposeRequest{SessionId: c.taskID, Port: port})
	if err != nil {
		return "", fmt.Errorf("Expose: %w", err)
	}
	return resp.GetUrl(), nil
}

func (c *Client) Unexpose(ctx context.Context) error {
	if _, err := c.rpc.Unexpose(ctx, &agentfleetv1.UnexposeRequest{SessionId: c.taskID}); err != nil {
		return fmt.Errorf("Unexpose: %w", err)
	}
	return nil
}

// RequestService provisions or reuses a shared Postgres/Redis and returns its
// connection string. The repo is not a parameter: core owns the session row,
// so it resolves which repo this session is on rather than trusting a pod to
// say — the same reason every other call here is keyed by taskID alone.
func (c *Client) RequestService(ctx context.Context, kind string) (string, error) {
	resp, err := c.rpc.RequestService(ctx, &agentfleetv1.RequestServiceRequest{SessionId: c.taskID, Kind: kind})
	if err != nil {
		return "", fmt.Errorf("RequestService: %w", err)
	}
	return resp.GetDsn(), nil
}

// This client carries only what core alone can do: the transcript, the
// journal, questions, and the two cluster-RBAC operations above.
//
// The sandbox tool-call relay left in two stages. docs/adr/0045 moved the
// calls off this client so core was not in the path of a shell command, and
// docs/adr/0048 §6 removed the sandbox itself — so there is no second pod to
// dial, from a roster or otherwise, and the agent's tools are on its own pod.

// ListFiles, GetFileUploadURL, GetFileDownloadURL, and DeleteFile back the
// shared file space (docs/adr/0030) — the flat namespace isn't scoped to
// this sidecar's own task, so unlike every other agent-facing method here
// these don't pass c.taskID.

func (c *Client) ListFiles(ctx context.Context) ([]*agentfleetv1.FileMetadata, error) {
	resp, err := c.rpc.ListFiles(ctx, &agentfleetv1.ListFilesRequest{})
	if err != nil {
		return nil, fmt.Errorf("ListFiles: %w", err)
	}
	return resp.GetFiles(), nil
}

func (c *Client) GetFileUploadURL(ctx context.Context, filename, contentType string) (uploadURL, key, expiresAt string, err error) {
	resp, err := c.rpc.GetFileUploadUrl(ctx, &agentfleetv1.GetFileUploadUrlRequest{Filename: filename, ContentType: contentType})
	if err != nil {
		return "", "", "", fmt.Errorf("GetFileUploadUrl: %w", err)
	}
	return resp.GetUploadUrl(), resp.GetKey(), resp.GetExpiresAt(), nil
}

func (c *Client) GetFileDownloadURL(ctx context.Context, key string) (downloadURL, expiresAt string, err error) {
	resp, err := c.rpc.GetFileDownloadUrl(ctx, &agentfleetv1.GetFileDownloadUrlRequest{Key: key})
	if err != nil {
		return "", "", fmt.Errorf("GetFileDownloadUrl: %w", err)
	}
	return resp.GetDownloadUrl(), resp.GetExpiresAt(), nil
}

func (c *Client) DeleteFile(ctx context.Context, key string) error {
	_, err := c.rpc.DeleteFile(ctx, &agentfleetv1.DeleteFileRequest{Key: key})
	if err != nil {
		return fmt.Errorf("DeleteFile: %w", err)
	}
	return nil
}

// --- wrapper-facing (proxied by the local plain API) ---

// Heartbeat and SetTaskStatus used to live here. Both are deleted in
// docs/adr/0048: liveness reconciles against Kubernetes rather than a timer
// inside the worker, and a polymorphic session has no completion the worker
// is in a position to report.

func (c *Client) AppendJournal(ctx context.Context, repo, actor, eventType, payloadJSON string) error {
	_, err := c.rpc.AppendJournal(ctx, &agentfleetv1.AppendJournalRequest{
		Repo: repo, Actor: actor, EventType: eventType, PayloadJson: payloadJSON, Quarantined: c.Quarantine,
	})
	if err != nil {
		return fmt.Errorf("AppendJournal: %w", err)
	}
	return nil
}

// AuthorizeMemoryWrite asks core whether this session may write memory and where, from its stored set (ADR-0086 §2,
// §5). quarantine is true when the write goes to the quarantine repo. Any error means refuse: the tool fails closed.
func (c *Client) AuthorizeMemoryWrite(ctx context.Context) (quarantine bool, err error) {
	ek, err := c.effectKey("")
	if err != nil {
		return false, fmt.Errorf("AuthorizeMemoryWrite: %w", err)
	}
	r, err := c.rpc.AuthorizeMemoryWrite(ctx, &agentfleetv1.AuthorizeMemoryWriteRequest{SessionId: c.taskID, IdempotencyKey: ek})
	if err != nil {
		return false, fmt.Errorf("AuthorizeMemoryWrite: %w", err)
	}
	return r.GetQuarantine(), nil
}

// AuthorizeKubeRead asks core whether this session may run kubectl_read (ADR-0086 §2): its stored set must hold B and
// its definition grant cluster.read. Any error means refuse.
func (c *Client) AuthorizeKubeRead(ctx context.Context) error {
	ek, err := c.effectKey("")
	if err != nil {
		return fmt.Errorf("AuthorizeKubeRead: %w", err)
	}
	if _, err := c.rpc.AuthorizeKubeRead(ctx, &agentfleetv1.AuthorizeKubeReadRequest{SessionId: c.taskID, IdempotencyKey: ek}); err != nil {
		return fmt.Errorf("AuthorizeKubeRead: %w", err)
	}
	return nil
}

// JournalSearch mirrors journal.SearchOpts on core's side — a struct, not
// four positional strings, because Repo/Query/Since/Until are all string and
// a swapped pair would compile fine and silently return the wrong window.
type JournalSearch struct {
	Repo, Query, Since, Until string
	Limit                     int32
}

func (c *Client) SearchJournal(ctx context.Context, s JournalSearch) ([]*agentfleetv1.JournalEntry, error) {
	resp, err := c.rpc.SearchJournal(ctx, &agentfleetv1.SearchJournalRequest{
		Repo: s.Repo, Query: s.Query, Since: s.Since, Until: s.Until, Limit: s.Limit,
	})
	if err != nil {
		return nil, fmt.Errorf("SearchJournal: %w", err)
	}
	return resp.GetEntries(), nil
}

// SaveSessionID saves the SDK session id of thread ("" is main, the session's own) (docs/adr/0084 §4).
func (c *Client) SaveSessionID(ctx context.Context, sessionID, model, thread string) error {
	_, err := c.rpc.SaveAgentSessionId(ctx, &agentfleetv1.SaveAgentSessionIdRequest{
		SessionId: c.taskID, AgentSessionId: sessionID, Model: model, LeaseId: c.leaseID, ThreadKey: thread,
	})
	if err != nil {
		return fmt.Errorf("SaveSessionId: %w", err)
	}
	return nil
}

// StillHoldsLease is gone with the reclaim that created the race it guarded
// (docs/adr/0048). It had no production caller here either way.

// PushToolTelemetry pushes the diff-stat summary and, when core asked for them
// on a previous tick, the unified diffs it wanted. Returns the paths core wants
// diffed NEXT — this response is the only channel core has for asking the
// sidecar anything at all, since nothing outside the pod can dial it.
//
// summaryJSON may be empty: the tick is unconditional so that a quiet session
// still collects wanted paths, and core skips the transcript append in that
// case rather than writing a row every 5 seconds.
func (c *Client) PushToolTelemetry(ctx context.Context, summaryJSON, fileDiffsJSON string) ([]string, error) {
	resp, err := c.rpc.PushToolTelemetry(ctx, &agentfleetv1.PushToolTelemetryRequest{
		SessionId:     c.taskID,
		SummaryJson:   summaryJSON,
		FileDiffsJson: fileDiffsJSON,
	})
	if err != nil {
		return nil, fmt.Errorf("PushToolTelemetry: %w", err)
	}
	return resp.GetWantedPaths(), nil
}

// StreamHumanMessages opens the live feed and calls onEntry for each new
// human message — the mechanism that lets the wrapper feed streamInput()
// live (docs/adr/0021 point 2). Blocks until the stream ends or ctx is
// cancelled; callers run it in its own goroutine.
func (c *Client) StreamHumanMessages(ctx context.Context, sinceSeq int64, onEntry func(*agentfleetv1.TranscriptEntry)) error {
	stream, err := c.rpc.StreamHumanMessages(ctx, &agentfleetv1.StreamHumanMessagesRequest{SessionId: c.taskID, SinceSeq: sinceSeq, AgentSpecSha: c.agentSpecSHA()})
	if err != nil {
		return fmt.Errorf("StreamHumanMessages: open: %w", err)
	}
	for {
		entry, err := stream.Recv()
		if err != nil {
			return err // io.EOF on clean close, or ctx cancellation — caller decides how to treat it
		}
		onEntry(entry)
	}
}

// ViewLogs queries Loki for recent logs from fleet components or deployed
// apps. Used by the view_logs MCP tool to help agents debug issues by viewing
// logs from worker, sidecar, or deployed applications during e2e tests.
// Supports both duration-based queries and explicit RFC3339 timestamp ranges.
// Returns formatted log text suitable for agent consumption.
func (c *Client) ViewLogs(ctx context.Context, component, appName, namespace, level, duration string, limit int32, startTime, endTime, job, actionsTask string) (string, error) {
	resp, err := c.rpc.ViewLogs(ctx, &agentfleetv1.ViewLogsRequest{
		Component:   component,
		AppName:     appName,
		Namespace:   namespace,
		Level:       level,
		Duration:    duration,
		Limit:       limit,
		StartTime:   startTime,
		EndTime:     endTime,
		Job:         job,
		ActionsTask: actionsTask,
	})
	if err != nil {
		return "", fmt.Errorf("ViewLogs: %w", err)
	}
	return resp.GetLogsText(), nil
}

// GetTask fetches the task details from the database, including model and
// permission_mode. Used by the worker on startup to fetch fresh task data
// instead of relying on stale environment variables. CoreService.GetTask,
// not DashboardService.GetTask — DashboardService is a ConnectRPC handler
// mounted only on core's HTTP port, guarded by a same-origin CSRF header
// only the dashboard SPA can set (core/internal/dashboard/interceptor.go);
// it was never reachable over this gRPC connection at all, let alone by a
// non-browser caller.
//
// The whole response, not just the row: a definition session's AgentSpec and
// its sha ride beside it (docs/adr/0067 §4).
func (c *Client) GetTask(ctx context.Context) (*agentfleetv1.GetSessionResponse, error) {
	resp, err := c.rpc.GetSession(ctx, &agentfleetv1.GetSessionRequest{Id: c.taskID})
	if err != nil {
		return nil, fmt.Errorf("GetTask: %w", err)
	}
	return resp, nil
}

// SetPermissionMode persists the current permission mode to the database.
// Used by the worker to save the initial "default" mode or when the mode is
// changed via the dashboard. CoreService.SetPermissionMode — see GetTask's
// comment above on why this isn't DashboardService.
func (c *Client) SetPermissionMode(ctx context.Context, mode string) error {
	_, err := c.rpc.SetPermissionMode(ctx, &agentfleetv1.SetPermissionModeRequest{
		SessionId: c.taskID,
		Mode:      mode,
	})
	if err != nil {
		return fmt.Errorf("SetPermissionMode: %w", err)
	}
	return nil
}

// ConsumeGrant spends one of this pod's own session's one-time grants for
// tool and its input JSON (docs/adr/0082 §5): granted, and the decision it
// came from. taskID is this pod's identity, injected here, not an argument.
func (c *Client) ConsumeGrant(ctx context.Context, tool, inputJSON string) (*agentfleetv1.ConsumeGrantResponse, error) {
	res, err := c.rpc.ConsumeGrant(ctx, &agentfleetv1.ConsumeGrantRequest{SessionId: c.taskID, Tool: tool, InputJson: inputJSON})
	if err != nil {
		return nil, fmt.Errorf("ConsumeGrant: %w", err)
	}
	return res, nil
}

// ExportSpans sends the worker's finished spans (docs/adr/0081 §7). The pod's
// own session id is injected; core reads it only to bind the call to the lease.
func (c *Client) ExportSpans(ctx context.Context, spans []*agentfleetv1.WorkerSpan) (int32, error) {
	res, err := c.rpc.ExportSpans(ctx, &agentfleetv1.ExportSpansRequest{SessionId: c.taskID, Spans: spans})
	if err != nil {
		return 0, fmt.Errorf("ExportSpans: %w", err)
	}
	return res.GetAccepted(), nil
}

// UpdateSessionMeta relabels this pod's OWN session's title/description. A nil
// title or description leaves that field unchanged. taskID is this pod's
// identity, injected here, not an argument.
func (c *Client) UpdateSessionMeta(ctx context.Context, title, description *string) error {
	_, err := c.rpc.UpdateSessionMeta(ctx, &agentfleetv1.UpdateSessionMetaRequest{
		SessionId:   c.taskID,
		Title:       title,
		Description: description,
	})
	if err != nil {
		return fmt.Errorf("UpdateSessionMeta: %w", err)
	}
	return nil
}

// PublishEvent publishes an event to the bridge as this session
// (docs/adr/0078 §8). Core sets the actor, causation, hops and trust.
func (c *Client) PublishEvent(ctx context.Context, typ, subject, text, key string) (*agentfleetv1.PublishEventResponse, error) {
	ek, err := c.effectKey(key)
	if err != nil {
		return nil, fmt.Errorf("PublishEvent: %w", err)
	}
	res, err := c.rpc.PublishEvent(ctx, &agentfleetv1.PublishEventRequest{
		SessionId: c.taskID, Type: typ, Subject: subject, Text: text, IdempotencyKey: ek,
	})
	if err != nil {
		return nil, fmt.Errorf("PublishEvent: %w", err)
	}
	return res, nil
}

// DraftCard drafts a decision card as this session (docs/adr/0082 slice 2).
// Core fills the writer, the subject url, expires_at and the option ids; the
// session id is this pod's, overwriting whatever the caller set.
func (c *Client) DraftCard(ctx context.Context, req *agentfleetv1.DraftCardRequest) (*agentfleetv1.DraftCardResponse, error) {
	req.SessionId = c.taskID
	ek, err := c.effectKey(req.IdempotencyKey)
	if err != nil {
		return nil, fmt.Errorf("DraftCard: %w", err)
	}
	req.IdempotencyKey = ek
	res, err := c.rpc.DraftCard(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("DraftCard: %w", err)
	}
	return res, nil
}

// SubmitReview posts a PR review as this session (docs/adr/0082 slice 5).
// Core checks the grant and the thread; the provisioner posts it. The
// session id is this pod's, overwriting whatever the caller set.
func (c *Client) SubmitReview(ctx context.Context, req *agentfleetv1.SubmitReviewRequest) (*agentfleetv1.SubmitReviewResponse, error) {
	req.SessionId = c.taskID
	ek, err := c.effectKey("")
	if err != nil {
		return nil, fmt.Errorf("SubmitReview: %w", err)
	}
	req.IdempotencyKey = ek
	res, err := c.rpc.SubmitReview(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("SubmitReview: %w", err)
	}
	return res, nil
}

// SpawnWorker starts one run of a definition on this character's spawns.allow (docs/adr/0084 §6). The key is the
// effect key inside a standing turn, so a replayed turn starts nothing twice.
func (c *Client) SpawnWorker(ctx context.Context, definition, input, key string) (*agentfleetv1.SpawnWorkerResponse, error) {
	ek, err := c.effectKey(key)
	if err != nil {
		return nil, fmt.Errorf("SpawnWorker: %w", err)
	}
	res, err := c.rpc.SpawnWorker(ctx, &agentfleetv1.SpawnWorkerRequest{
		SessionId: c.taskID, Definition: definition, Input: input, IdempotencyKey: ek,
	})
	if err != nil {
		return nil, fmt.Errorf("SpawnWorker: %w", err)
	}
	return res, nil
}

// WaitForResult long-polls one of this character's own spawned runs.
func (c *Client) WaitForResult(ctx context.Context, threadID string, waitSeconds int32) (*agentfleetv1.WaitForResultResponse, error) {
	res, err := c.rpc.WaitForSpawn(ctx, &agentfleetv1.WaitForSpawnRequest{SessionId: c.taskID, ThreadId: threadID, WaitSeconds: waitSeconds})
	if err != nil {
		return nil, fmt.Errorf("WaitForResult: %w", err)
	}
	return res, nil
}

// OpenIssue opens a GitHub issue in a repo this character's definition owns.
func (c *Client) OpenIssue(ctx context.Context, repo, title, body, key string) (*agentfleetv1.OpenIssueResponse, error) {
	ek, err := c.effectKey(key)
	if err != nil {
		return nil, fmt.Errorf("OpenIssue: %w", err)
	}
	res, err := c.rpc.OpenIssue(ctx, &agentfleetv1.OpenIssueRequest{SessionId: c.taskID, Repo: repo, Title: title, Body: body, IdempotencyKey: ek})
	if err != nil {
		return nil, fmt.Errorf("OpenIssue: %w", err)
	}
	return res, nil
}

// ForgeList lists a repo's issues or pulls; core's provisioner withholds every untrusted author's title.
func (c *Client) ForgeList(ctx context.Context, repo, kind, state string) (*agentfleetv1.ListForgeItemsResponse, error) {
	res, err := c.rpc.ForgeList(ctx, &agentfleetv1.ForgeListRequest{SessionId: c.taskID, Repo: repo, Kind: kind, State: state})
	if err != nil {
		return nil, fmt.Errorf("ForgeList: %w", err)
	}
	return res, nil
}

// ForgeRead reads one issue or PR with its comments; every untrusted author's prose comes back withheld.
func (c *Client) ForgeRead(ctx context.Context, repo, kind string, number int64) (*agentfleetv1.ReadForgeItemResponse, error) {
	res, err := c.rpc.ForgeRead(ctx, &agentfleetv1.ForgeReadRequest{SessionId: c.taskID, Repo: repo, Kind: kind, Number: number})
	if err != nil {
		return nil, fmt.Errorf("ForgeRead: %w", err)
	}
	return res, nil
}

// ForgeCI asks one CI question (runs, jobs, log, statuses); the provisioner builds the URL and withholds a person's text.
func (c *Client) ForgeCI(ctx context.Context, repo, kind string, runID, jobID int64, ref string) (*agentfleetv1.ReadForgeCIResponse, error) {
	res, err := c.rpc.ForgeCI(ctx, &agentfleetv1.ForgeCIRequest{SessionId: c.taskID, Repo: repo, Kind: kind, RunId: runID, JobId: jobID, Ref: ref})
	if err != nil {
		return nil, fmt.Errorf("ForgeCI: %w", err)
	}
	return res, nil
}

// ForgeComment comments on an issue or PR whose author is trusted; any other is refused. Without a key of the
// caller's (and outside a standing turn, where core's effect key replaces it) the key is a hash of the session, repo,
// number and body, so a retry of the same comment is the same effect.
func (c *Client) ForgeComment(ctx context.Context, repo string, number int64, body, key string) (*agentfleetv1.CommentForgeItemResponse, error) {
	if key == "" {
		h := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d\x00%s", c.taskID, repo, number, body)))
		key = "fc:" + hex.EncodeToString(h[:16])
	}
	ek, err := c.effectKey(key)
	if err != nil {
		return nil, fmt.Errorf("ForgeComment: %w", err)
	}
	res, err := c.rpc.ForgeComment(ctx, &agentfleetv1.ForgeCommentRequest{SessionId: c.taskID, Repo: repo, Number: number, Body: body, IdempotencyKey: ek})
	if err != nil {
		return nil, fmt.Errorf("ForgeComment: %w", err)
	}
	return res, nil
}

// Speak says one line to the owner's browser (docs/adr/0084 §7). Inside a standing turn the key is core's effect key,
// which also names the turn core bounds the lines by. It reports whether a browser was watching.
func (c *Client) Speak(ctx context.Context, text, face, key string) (bool, error) {
	ek, err := c.effectKey(key)
	if err != nil {
		return false, fmt.Errorf("Speak: %w", err)
	}
	res, err := c.rpc.Speak(ctx, &agentfleetv1.SpeakRequest{SessionId: c.taskID, Text: text, Face: face, IdempotencyKey: ek})
	if err != nil {
		return false, fmt.Errorf("Speak: %w", err)
	}
	return res.GetDelivered(), nil
}

// ListResponderCards reads the first responders' cards and remediations, typed fields only.
func (c *Client) ListResponderCards(ctx context.Context, since string, limit int32) (*agentfleetv1.ListResponderCardsResponse, error) {
	res, err := c.rpc.ListResponderCards(ctx, &agentfleetv1.ListResponderCardsRequest{SessionId: c.taskID, Since: since, Limit: limit})
	if err != nil {
		return nil, fmt.Errorf("ListResponderCards: %w", err)
	}
	return res, nil
}

// QueryMetrics runs a read-only PromQL query through core: an instant query when start is empty, else a range query.
func (c *Client) QueryMetrics(ctx context.Context, query, start, end string, stepSeconds int32) (string, error) {
	res, err := c.rpc.QueryMetrics(ctx, &agentfleetv1.CoreQueryMetricsRequest{SessionId: c.taskID, Query: query, Start: start, End: end, StepSeconds: stepSeconds})
	if err != nil {
		return "", fmt.Errorf("QueryMetrics: %w", err)
	}
	return res.GetResultJson(), nil
}

// --- inter-agent coordination (docs/adr/0041) ---
//
// The caller's own task id is injected here rather than accepted from the
// agent: it is this pod's identity, not an argument, and letting a prompt
// claim to come from another session would defeat both the self-prompt
// guard and the attribution in the delivered message.

func (c *Client) ListPeerSessions(ctx context.Context) ([]*agentfleetv1.SessionSummary, error) {
	resp, err := c.rpc.ListPeerSessions(ctx, &agentfleetv1.ListPeerSessionsRequest{CallerSessionId: c.taskID})
	if err != nil {
		return nil, fmt.Errorf("ListSessions: %w", err)
	}
	return resp.GetSessions(), nil
}

func (c *Client) PromptSession(ctx context.Context, targetTaskID, text string, depth int32) (*agentfleetv1.PromptSessionResponse, error) {
	resp, err := c.rpc.PromptSession(ctx, &agentfleetv1.PromptSessionRequest{
		CallerSessionId: c.taskID, TargetSessionId: targetTaskID, Text: text, Depth: depth,
	})
	if err != nil {
		return nil, fmt.Errorf("PromptSession: %w", err)
	}
	return resp, nil
}

func (c *Client) WaitForSessionState(ctx context.Context, targetTaskID string, until []string, timeoutMs int32, afterSeq int64) (*agentfleetv1.WaitForSessionStateResponse, error) {
	resp, err := c.rpc.WaitForSessionState(ctx, &agentfleetv1.WaitForSessionStateRequest{
		TargetSessionId: targetTaskID, Until: until, TimeoutMs: timeoutMs, AfterSeq: afterSeq,
	})
	if err != nil {
		return nil, fmt.Errorf("WaitForSessionState: %w", err)
	}
	return resp, nil
}
