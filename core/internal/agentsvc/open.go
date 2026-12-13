package agentsvc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/dashboard"
	"github.com/MohammadBnei/agent-fleet/core/internal/errkeys"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

const (
	maxKey   = 512
	maxActor = 200
	// A client's open threads; a member's is maxOpenThreads.
	maxClientThreads = 500
	// A client's single-shot runs with no result yet: Invoke's cap.
	maxClientRuns = 500
)

// openSlots bounds concurrent Opens and invokeSlots concurrent Invokes (each
// holds a pooled connection for its locks), apart so headless runs never
// crowd out event delivery. pgxpool's default is at least 4 connections:
// three held leave one for their queries.
var (
	openSlots   = make(chan struct{}, 2)
	invokeSlots = make(chan struct{}, 1)
)

// threadLock's second part is the definition, or roleLockKey for a role thread.
func threadLock(owner, definition, threadKey string) string {
	return "thread\x00" + owner + "\x00" + definition + "\x00" + threadKey
}

// Open is a client's resume-or-create of a thread (docs/adr/0066 §6-7).
// The request claims its idempotency key before any warm; a retry with the
// same key re-runs only what did not finish, and a finished one returns its
// thread and starts nothing.
//
// Open takes resident threads only: a single-shot run comes in through
// Invoke alone (docs/adr/0070 §1).
func (s *Server) Open(ctx context.Context, req *connect.Request[agentfleetv1.OpenRequest]) (*connect.Response[agentfleetv1.OpenResponse], error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	return s.open(ctx, p, req.Msg, "")
}

// ErrNeedsWake is Open's FailedPrecondition for an event with no open thread
// that may not open one (docs/adr/0078 §5): the one case the dispatcher turns
// into a proposal. errors.Is sees it through the connect error.
var ErrNeedsWake = errors.New("no open thread for this key, and a new one needs wake")

// AsClient is the context an in-process client (no tokenRef, docs/adr/0066
// §3) calls AgentService with, the bridge's dispatcher. A client reachable
// over :9091 is refused: its rights belong to its bearer.
func (s *Server) AsClient(ctx context.Context, client string) (context.Context, error) {
	for _, c := range s.definitions.Clients() {
		if c.Name == client {
			if c.Spec.TokenRef != "" {
				return nil, fmt.Errorf("client %q is not in-process", client)
			}
			return withPrincipal(ctx, Principal{Client: client}), nil
		}
	}
	return nil, fmt.Errorf("client %q is not registered", client)
}

// OpenAsAdmin opens an event proposal (docs/adr/0078 §5): a platform admin's
// click is the human gate (docs/adr/0048 §1), so the thread opens through
// client's Open, waking, with the admin as the actor and no actors.allow
// check. The caller has checked the admin. wakeSet is the proposal's own set: the click opens the gate, it does not
// make an untrusted sender's text trusted.
func (s *Server) OpenAsAdmin(ctx context.Context, client, adminSub, wakeSet string, m *agentfleetv1.OpenRequest) (*agentfleetv1.OpenResponse, error) {
	ctx, err := s.AsClient(ctx, client)
	if err != nil {
		return nil, errkeys.Connect(connect.CodeFailedPrecondition, errkeys.KeyInternal, err)
	}
	p, _ := FromContext(ctx)
	m.Actor, m.Wake = "admin:"+adminSub, true
	res, err := s.open(ctx, p, m, wakeSet)
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func (s *Server) open(ctx context.Context, p Principal, m *agentfleetv1.OpenRequest, forceSet string) (*connect.Response[agentfleetv1.OpenResponse], error) {
	switch {
	case m.GetThreadKey() == "" || len(m.GetThreadKey()) > maxKey:
		return nil, errkeys.Connect(connect.CodeInvalidArgument, errkeys.KeyInternal, fmt.Errorf("thread_key is required and at most %d bytes", maxKey))
	case m.GetIdempotencyKey() == "" || len(m.GetIdempotencyKey()) > maxKey:
		return nil, errkeys.Connect(connect.CodeInvalidArgument, errkeys.KeyInternal, fmt.Errorf("idempotency_key is required and at most %d bytes", maxKey))
	case m.GetMessage() == "" || len(m.GetMessage()) > maxText:
		return nil, errkeys.Connect(connect.CodeInvalidArgument, errkeys.KeyInternal, fmt.Errorf("message is required and at most %d bytes", maxText))
	// requestSHA joins its parts with NUL, so no part may hold one.
	case strings.ContainsRune(m.GetActor()+m.GetMessage()+m.GetThreadKey()+m.GetCausationId()+m.GetDefinition()+m.GetRole()+m.GetRepo()+m.GetModel(), 0):
		return nil, errkeys.Connect(connect.CodeInvalidArgument, errkeys.KeyInternal, errors.New("a NUL byte is not allowed in the request"))
	case len(m.GetActor()) > maxActor || len(m.GetCausationId()) > maxKey:
		return nil, errkeys.Connect(connect.CodeInvalidArgument, errkeys.KeyInternal, errors.New("actor or causation_id is too long"))
	case m.GetVisibility() != "shared" && m.GetVisibility() != "private":
		return nil, errkeys.Connect(connect.CodeInvalidArgument, errkeys.KeyInternal, errors.New(`visibility must be "shared" or "private"`))
	// interaction is ignored (docs/adr/0070 §2): every session can ask.
	case m.GetLifecycle() != "resident":
		return nil, errkeys.Connect(connect.CodeFailedPrecondition, errkeys.KeyInternal, errors.New(`Open takes lifecycle "resident": a single-shot run is Invoke's`))
	}
	// A waking message's set (ADR-0091 §4): an actor the client may claim (exact, fail closed, an empty actor never
	// claims) wakes with BC, any other with AB. A thread's set is fixed at create, so resolveThread refuses a wake
	// lower than the thread's; a new thread opens AB for it, never an error.
	// forceSet is OpenAsAdmin's: the proposal says how far its sender is trusted, the admin's click does not raise it.
	wakeSet := sessions.TrustFor(sessions.TierFleet)
	switch {
	case forceSet != "":
		wakeSet = forceSet
	case m.GetWake() && !s.mayClaim(p.Client, m.GetActor()):
		wakeSet = "AB"
	}
	tg, err := s.resolveTarget(ctx, p, m.GetDefinition(), m.GetRole(), m.GetRepo(), m.GetModel(), wakeSet, "", m.GetWake())
	if err != nil {
		return nil, err
	}
	if !tg.isRole() {
		if err := dashboard.StandingOnly(tg.head.Effective); err != nil {
			return nil, err
		}
		if !allows(tg.head.Effective.Lifecycle, m.GetLifecycle()) {
			return nil, errkeys.Connect(connect.CodeFailedPrecondition, errkeys.KeyInternal, errors.New("this definition does not take that lifecycle"))
		}
	}

	owner, key := p.owner(), m.GetIdempotencyKey()
	// Every field that decides trust is part of the request's identity, so a
	// retry cannot quietly turn a non-waking message into a waking one.
	// The fifth slot was the tainted flag, gone (docs/adr/0082 §3). A claim
	// stored before holds either value, so either matches.
	// ponytail: drop the tainted hash once no claim predates 000026.
	hash := func(tainted string) string {
		return requestSHA(m.GetDefinition(), m.GetThreadKey(), m.GetMessage(), fmt.Sprint(m.GetWake()), tainted,
			m.GetActor(), m.GetCausationId(), m.GetVisibility(), requestInteraction, m.GetLifecycle())
	}
	// ponytail: a refusal below leaves the claim pending; harmless, a retry is refused the same way.
	shas := []string{hash("false"), hash("true")}
	if tg.isRole() {
		// Its own shape, from "@role": no stored claim is a role's, and a definition's hash above stays as it was.
		shas = []string{roleRequestSHA(m.GetRole(), m.GetRepo(), m.GetModel(), m.GetThreadKey(), m.GetMessage(), fmt.Sprint(m.GetWake()),
			m.GetActor(), m.GetCausationId(), m.GetVisibility(), requestInteraction, m.GetLifecycle())}
	}
	claim, delivered, seq, release, err := s.claimRequest(ctx, openSlots, owner, key, []string{threadLock(owner, tg.lockKey(), m.GetThreadKey())}, shas...)
	defer release()
	if err != nil {
		return nil, err
	}
	if delivered != "" {
		return connect.NewResponse(&agentfleetv1.OpenResponse{ThreadId: delivered, Seq: seq}), nil
	}

	t, predecessor, err := s.resolveThread(ctx, p, tg, claim, m, wakeSet)
	if err != nil {
		return nil, err
	}
	fresh := t == nil
	if fresh {
		if !m.GetWake() {
			// The dispatcher files a proposal instead (ADR-0071 §6).
			return nil, errkeys.Connect(connect.CodeFailedPrecondition, errkeys.KeyInternal, ErrNeedsWake)
		}
		if n, err := s.sessions.OpenThreads(ctx, owner); err != nil {
			return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
		} else if n >= maxClientThreads {
			return nil, errkeys.Connect(connect.CodeResourceExhausted, errkeys.KeyThreadCap, fmt.Errorf("this client has %d open threads; close some first", n))
		}
		params := sessions.CreateParams{
			Owner: owner, Visibility: m.GetVisibility(), Lifecycle: m.GetLifecycle(),
			Invoker: p.Client, ThreadKey: m.GetThreadKey(), TrustSet: wakeSet,
		}
		tg.apply(&params)
		if t, err = s.dash.CreateThread(ctx, tg.headPtr(), m.GetThreadKey(), params); err != nil {
			return nil, err
		}
	}
	if err := s.sessions.PointClaim(ctx, owner, key, t.ID); err != nil {
		return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}

	// wake alone decides: the dispatcher's address-only gate is what keeps a
	// stranger from starting work (docs/adr/0082 §1-§3).
	contextOnly := !m.GetWake()
	text := m.GetMessage()
	if predecessor != "" {
		text = fmt.Sprintf("[continues thread %s, which can no longer run]\n%s", predecessor, text)
	}
	if !contextOnly {
		// Warm BEFORE appending, never after — see dashboard.WarmIfIdle.
		_, release, err := s.dash.WarmForAppend(ctx, t.ID)
		defer release()
		if err != nil {
			if fresh {
				// A thread this call created and could not start would hold
				// the key with nothing in it, and later events would land
				// in a session that never ran (docs/adr/0078 §5): archive
				// it, whatever refused the warm, and a retry creates the
				// thread again.
				if _, aerr := s.dash.ArchiveSession(ctx, connect.NewRequest(&agentfleetv1.ArchiveSessionRequest{SessionId: t.ID})); aerr != nil {
					slog.WarnContext(ctx, "agentsvc Open: archive a thread the warm refused", "sessionId", t.ID, "error", aerr)
				}
			}
			return nil, err // the claim stays pending; a retry resumes here
		}
	}
	seq, err = s.sessions.AppendClaimed(ctx, owner, key, sessions.ClaimedEntry{
		SessionID: t.ID, Text: text, AuthorSub: owner, AuthorName: owner,
		Actor: m.GetActor(), CausationID: m.GetCausationId(),
		ContextOnly: contextOnly,
	})
	if errors.Is(err, sessions.ErrArchived) {
		// Closed under us: the claim stays pending, and the retry resolves
		// the thread again.
		return nil, errkeys.Connect(connect.CodeAborted, errkeys.KeyInternal, err)
	}
	if err != nil {
		return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}
	return connect.NewResponse(&agentfleetv1.OpenResponse{ThreadId: t.ID, Seq: seq}), nil
}

// claimRequest is docs/adr/0066 §7 steps 1-4's first half, for Open and
// Invoke: under slots (openSlots or invokeSlots) and the key's lock (plus extra locks), it claims
// key for shas[0], refuses a used key's other request (any of shas matches a
// stored claim), and returns the session an earlier attempt delivered to,
// with its seq, or the pending claim. release is never nil; the caller holds
// it until it answers.
func (s *Server) claimRequest(ctx context.Context, slots chan struct{}, owner, key string, extra []string, shas ...string) (claim sessions.Claim, delivered string, seq int64, release func(), err error) {
	release = func() {}
	// Each request holds one pooled connection for its locks while it runs,
	// and its own queries need more: a bound keeps a burst from taking the
	// whole pool (docs/adr/0066 §7's "nothing ever blocks in the database").
	select {
	case slots <- struct{}{}:
	default:
		return claim, "", 0, release, errkeys.Connect(connect.CodeAborted, errkeys.KeyInternal, errors.New("too many requests in progress, retry"))
	}
	lock, err := s.sessions.TryLock(ctx, append([]string{"req\x00" + owner + "\x00" + key}, extra...)...)
	if err != nil {
		<-slots
		if errors.Is(err, sessions.ErrBusy) {
			return claim, "", 0, release, errkeys.Connect(connect.CodeAborted, errkeys.KeyInternal, err)
		}
		return claim, "", 0, release, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}
	release = func() { lock.Release(); <-slots }
	claim, err = s.sessions.ClaimRequest(ctx, owner, key, shas[0])
	if err != nil {
		return claim, "", 0, release, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}
	// Step 3 before step 2: a different request on a used key is refused,
	// never answered with the earlier request's result.
	if !slices.Contains(shas, claim.RequestSHA) {
		return claim, "", 0, release, errkeys.Connect(connect.CodeFailedPrecondition, errkeys.KeyInternal, errors.New("this idempotency_key was used for a different request"))
	}
	// Step 2: done is final, even when its session row was later deleted.
	if claim.Done {
		if claim.SessionID == "" {
			return claim, "", 0, release, errkeys.Connect(connect.CodeFailedPrecondition, errkeys.KeyInternal, errors.New("this request was delivered to a thread that no longer exists"))
		}
		seq, _, _ := s.sessions.FinishClaim(ctx, owner, key, claim.SessionID)
		return claim, claim.SessionID, seq, release, nil
	}
	// Step 4: delivered by an earlier attempt that crashed before marking it.
	if claim.SessionID != "" {
		seq, found, err := s.sessions.FinishClaim(ctx, owner, key, claim.SessionID)
		if err != nil {
			return claim, "", 0, release, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
		}
		if found {
			return claim, claim.SessionID, seq, release, nil
		}
	}
	return claim, "", 0, release, nil
}

// resolveThread is step 4: the claim's session if still open, else the
// thread's open session. A waking Open replaces a thread that can no longer
// warm (§6) and returns the old id as predecessor. nil means create.
func (s *Server) resolveThread(ctx context.Context, p Principal, tg target, claim sessions.Claim, m *agentfleetv1.OpenRequest, wakeSet string) (*sessions.Session, string, error) {
	var t *sessions.Session
	if claim.SessionID != "" {
		got, err := s.sessions.Get(ctx, claim.SessionID)
		if err != nil && !errors.Is(err, sessions.ErrNotFound) {
			return nil, "", errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
		}
		if got != nil && got.ArchivedAt == nil {
			t = got
		}
	}
	if t == nil {
		got, err := tg.openThread(ctx, s.sessions, p.Client, m.GetThreadKey())
		if err != nil {
			return nil, "", errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
		}
		t = got
	}
	if t == nil {
		return nil, "", nil
	}
	if deref(t.Lifecycle, "resident") != m.GetLifecycle() || deref(t.Visibility, "") != m.GetVisibility() {
		return nil, "", errkeys.Connect(connect.CodeFailedPrecondition, errkeys.KeyInternal, errors.New("this thread was opened with a different lifecycle or visibility"))
	}
	// A thread's set is fixed at create (ADR-0091 §4): a lower wake is refused before it can replace or append.
	if m.GetWake() && sessions.Lower(wakeSet, t.TrustSet) {
		return nil, "", errkeys.Connect(connect.CodePermissionDenied, errkeys.KeyInternal, fmt.Errorf("a %s wake is lower than this thread's %s", wakeSet, t.TrustSet))
	}
	// Only a waking message replaces a thread; context must neither end the
	// thread nor open a new one.
	if m.GetWake() && (!tg.pinnedTo(t) || t.SweptAt != nil) {
		if _, err := s.dash.ArchiveSession(ctx, connect.NewRequest(&agentfleetv1.ArchiveSessionRequest{SessionId: t.ID})); err != nil {
			return nil, "", err
		}
		return nil, t.ID, nil
	}
	return t, "", nil
}

// CloseThread archives a client's open thread (the bridge, when a PR merges
// or an alert resolves). Archiving tears down its pod.
func (s *Server) CloseThread(ctx context.Context, req *connect.Request[agentfleetv1.CloseThreadRequest]) (*connect.Response[agentfleetv1.CloseThreadResponse], error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	m := req.Msg
	if (m.GetDefinition() == "") == (m.GetRole() == "") || (m.GetRole() != "" && m.GetRepo() == "") {
		return nil, invalid(errors.New("name exactly one of definition and role, and a repo with a role"))
	}
	tg := target{name: m.GetDefinition(), role: m.GetRole(), repo: m.GetRepo()}
	lock, err := s.sessions.TryLock(ctx, threadLock(p.owner(), tg.lockKey(), m.GetThreadKey()))
	if errors.Is(err, sessions.ErrBusy) {
		return nil, errkeys.Connect(connect.CodeAborted, errkeys.KeyInternal, err)
	}
	if err != nil {
		return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}
	defer lock.Release()
	t, err := tg.openThread(ctx, s.sessions, p.Client, m.GetThreadKey())
	if err != nil {
		return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}
	if t == nil {
		return nil, errNoThread
	}
	if _, err := s.dash.ArchiveSession(ctx, connect.NewRequest(&agentfleetv1.ArchiveSessionRequest{SessionId: t.ID})); err != nil {
		return nil, err
	}
	return connect.NewResponse(&agentfleetv1.CloseThreadResponse{}), nil
}

func (s *Server) mayClaim(client, actor string) bool {
	if actor == "" {
		return false
	}
	for _, c := range s.definitions.Clients() {
		if c.Name == client {
			return slices.Contains(c.Spec.Actors.Allow, actor)
		}
	}
	return false
}

// requestInteraction stands in the request hash where interaction was
// (docs/adr/0070 §2): Open only ever took "ask", so claims stored with the
// real value still match. Kept after release two dropped the field: a
// claim is never deleted, so the hash's shape is frozen.
const requestInteraction = "ask"

// requestSHA is §7's request identity: the same key with another request is
// refused. NUL-separated, since a thread key may hold any other byte.
func requestSHA(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
