package agentsvc

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/MohammadBnei/agent-fleet/core/internal/dashboard"
	"github.com/MohammadBnei/agent-fleet/core/internal/errkeys"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// Bounds on what a member can write: open threads per owner (CreateThread
// provisions nothing, so no warm-time cap counts them), a title, and one
// message.
const (
	maxOpenThreads = 50
	maxTitle       = 200
	maxText        = 64 << 10
)

// One answer for "not yours" and "does not exist" (docs/adr/0066 §4), so
// private threads cannot be enumerated.
var errNoThread = connect.NewError(connect.CodeNotFound, errors.New("no such thread"))

// owner is the principal's owner key: the member's sub, or client:<name>.
// mayWake is ADR-0091 §4 for a post or an answer, which wakes the thread as AB: only the owner or an admin may wake
// a thread holding more. An island is a member (F1): its page's scripts hold the cookie, so the owner exemption
// needs no origin.
func (p Principal) mayWake(t *sessions.Session) bool {
	if p.Admin() || !sessions.Lower("AB", t.TrustSet) {
		return true
	}
	return p.Origin == "" && t.Owner != nil && *t.Owner == p.owner()
}

func (p Principal) owner() string {
	if p.Member != nil {
		return p.Member.Sub
	}
	return "client:" + p.Client
}

// thread loads a role session the caller may see (docs/adr/0067 §2).
func (s *Server) thread(ctx context.Context, p Principal, id string) (*sessions.Session, error) {
	return s.lookup(ctx, p, id, false)
}

// lookup is thread, and with endedRuns also a single-shot run archived when
// it ended (docs/adr/0070 §7), so WaitForResult still reads its result.
func (s *Server) lookup(ctx context.Context, p Principal, id string, endedRuns bool) (*sessions.Session, error) {
	if _, err := uuid.Parse(id); err != nil {
		return nil, errNoThread
	}
	t, err := s.sessions.Get(ctx, id)
	hidden := func() bool {
		return t.ArchivedAt != nil && (!endedRuns || deref(t.Lifecycle, "") != singleShot)
	}
	if errors.Is(err, sessions.ErrNotFound) || (err == nil && (!t.HasSpec() || hidden())) {
		return nil, errNoThread
	}
	if err != nil {
		return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}
	if !canSee(p, t) {
		return nil, errNoThread
	}
	return t, nil
}

// canSee: a role thread (docs/adr/0091 §1) has no audience, only its owner and an admin see it. A thread still
// pinned to a retired definition is an admin's alone.
func canSee(p Principal, t *sessions.Session) bool {
	if p.Admin() {
		return true
	}
	return t.DefinitionName == nil && t.Owner != nil && *t.Owner == p.owner()
}

// canAnswer is who may post into or answer a thread they can see
// (docs/adr/0067 §2): never another member's or a client's private thread.
func canAnswer(p Principal, t *sessions.Session) bool {
	if p.Admin() {
		return true
	}
	if t.Owner != nil && *t.Owner == p.owner() {
		return true
	}
	return p.Member != nil && t.Visibility != nil && *t.Visibility == "shared"
}

func deref(s *string, def string) string {
	if s == nil {
		return def
	}
	return *s
}

func timeOrEmpty(t *time.Time) string {
	if t == nil {
		return ""
	}
	return transcript.RFC3339OrEmpty(*t)
}

// ListThreads answers empty: it listed the threads of the definitions a caller could use, and none is left
// (docs/adr/0091 step 12). A client finds its role threads through Open and Invoke.
func (s *Server) ListThreads(ctx context.Context, _ *connect.Request[agentfleetv1.ListThreadsRequest]) (*connect.Response[agentfleetv1.ListThreadsResponse], error) {
	if _, err := principal(ctx); err != nil {
		return nil, err
	}
	return connect.NewResponse(&agentfleetv1.ListThreadsResponse{}), nil
}

// CreateThread is refused: it opened a thread on a definition, and none is left (docs/adr/0091 step 12). A client
// opens a role thread with Open.
func (s *Server) CreateThread(ctx context.Context, _ *connect.Request[agentfleetv1.CreateThreadRequest]) (*connect.Response[agentfleetv1.CreateThreadResponse], error) {
	if _, err := principal(ctx); err != nil {
		return nil, err
	}
	return nil, errkeys.Connect(connect.CodeNotFound, errkeys.KeyDefinitionUnavailable, errors.New("definitions are retired (docs/adr/0091 step 12): open a role thread"))
}

// PostMessage keeps the console's warm-then-append with a server-minted key
// (docs/adr/0066 §7). A thread whose definition changed is not moved: the
// member decides to continue in a new one (§6).
func (s *Server) PostMessage(ctx context.Context, req *connect.Request[agentfleetv1.AgentServicePostMessageRequest]) (*connect.Response[agentfleetv1.AgentServicePostMessageResponse], error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Msg.GetText() == "" || len(req.Msg.GetText()) > maxText {
		return nil, errkeys.Connect(connect.CodeInvalidArgument, errkeys.KeyInternal, fmt.Errorf("text is required and at most %d bytes", maxText))
	}
	t, err := s.thread(ctx, p, req.Msg.GetThreadId())
	if err != nil {
		return nil, err
	}
	if !canAnswer(p, t) {
		return nil, errkeys.Connect(connect.CodePermissionDenied, errkeys.KeyInternal, errors.New("you cannot post to this thread"))
	}
	if !p.mayWake(t) {
		return nil, errkeys.Connect(connect.CodePermissionDenied, errkeys.KeyInternal, errors.New("only the owner may post to this thread"))
	}
	// A role thread keeps its stored spec until a waking Open or Invoke replaces it (resolveThread compares the sha).
	if t.DefinitionName != nil {
		// The words' prefix stays one release for clients that still read it (mountain plan/15 §4: the key is the API).
		return nil, errkeys.Connect(connect.CodeFailedPrecondition, errkeys.KeyDefinitionChanged, errors.New("DEFINITION_CHANGED: start a new thread"))
	}
	// Warm BEFORE appending, never after — see dashboard.WarmIfIdle.
	_, release, err := s.dash.WarmForAppend(ctx, t.ID)
	defer release()
	if err != nil {
		return nil, err
	}
	seq, err := s.transcr.AppendAuthored(ctx, t.ID, p.author(), req.Msg.GetText(), "discussion", uuid.NewString(), nil)
	if err != nil {
		return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}
	return connect.NewResponse(&agentfleetv1.AgentServicePostMessageResponse{Seq: seq}), nil
}

func (p Principal) author() transcript.Author {
	if p.Member != nil {
		return transcript.Author{Sub: p.Member.Sub, Name: p.Member.Email}
	}
	return transcript.Author{Sub: p.owner(), Name: p.owner()}
}

func entryToProto(p Principal, e transcript.Entry) *agentfleetv1.Entry {
	return &agentfleetv1.Entry{
		Seq: e.Seq, Type: dashboard.ProtoType(e.Type), From: e.From, Text: e.Text, ReplyTo: e.ReplyTo,
		CreatedAt: transcript.RFC3339OrEmpty(e.CreatedAt), AuthorName: e.AuthorName,
		ContextOnly: e.ContextOnly,
		Mine:        e.AuthorSub != "" && e.AuthorSub == p.author().Sub,
	}
}

func (s *Server) GetTranscript(ctx context.Context, req *connect.Request[agentfleetv1.AgentServiceGetTranscriptRequest]) (*connect.Response[agentfleetv1.AgentServiceGetTranscriptResponse], error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	t, err := s.thread(ctx, p, req.Msg.GetThreadId())
	if err != nil {
		return nil, err
	}
	limit := int(req.Msg.GetLimit())
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	entries, next, err := s.transcr.ReadSince(ctx, t.ID, req.Msg.GetSinceSeq(), limit)
	if err != nil {
		return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}
	out := &agentfleetv1.AgentServiceGetTranscriptResponse{NextSeq: next}
	for _, e := range entries {
		out.Entries = append(out.Entries, entryToProto(p, e))
	}
	return connect.NewResponse(out), nil
}

// streamMaxAge matches the console's: the client reconnects from its cursor.
// Visibility is checked at the start of each stream, so a revocation takes
// effect within it.
var streamMaxAge = 90 * time.Second

const streamPage = 100

// StreamTranscript wakes on the console's hub and reads the store itself,
// because the hub's entries are DashboardService's shape and carry no author.
func (s *Server) StreamTranscript(ctx context.Context, req *connect.Request[agentfleetv1.AgentServiceStreamTranscriptRequest], stream *connect.ServerStream[agentfleetv1.AgentServiceStreamTranscriptResponse]) error {
	p, err := principal(ctx)
	if err != nil {
		return err
	}
	t, err := s.thread(ctx, p, req.Msg.GetThreadId())
	if err != nil {
		return err
	}
	cursor := req.Msg.GetSinceSeq()
	// The hub only wakes this stream: it is subscribed at the store's head, and
	// the entries come from this stream's own cursor (the caller's since).
	head, err := s.transcr.LatestSeq(ctx, t.ID)
	if err != nil {
		return errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}
	wake, cancel := s.hub.Subscribe(t.ID, head)
	defer cancel()
	deadline := time.NewTimer(streamMaxAge)
	defer deadline.Stop()
	for {
		entries, next, err := s.transcr.ReadSince(ctx, t.ID, cursor, streamPage)
		if err != nil {
			return errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
		}
		for _, e := range entries {
			if err := stream.Send(&agentfleetv1.AgentServiceStreamTranscriptResponse{Entry: entryToProto(p, e)}); err != nil {
				return err
			}
		}
		cursor = next
		// A full page means more is waiting: read again before sleeping.
		if len(entries) == streamPage {
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case <-deadline.C:
			return nil
		case _, ok := <-wake:
			if !ok {
				return nil
			}
		}
	}
}
