// Package agentsvc is AgentService (docs/adr/0066): the API members and
// registered clients drive definition sessions through.
package agentsvc

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/auth"
	"github.com/MohammadBnei/agent-fleet/core/internal/errkeys"
	"github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1/agentfleetv1connect"
)

// Principal is who is calling, set by the listener's interceptor (docs/adr/0066
// §1): a member on :8080, a client on :9091. Exactly one of Member and Client
// is set.
type Principal struct {
	Member *auth.Identity
	Client string
	// Origin is set when a member calls from an island on another site
	// (docs/adr/0068): that page's scripts can send the cookie, so the call
	// gets member rights only, within the definitions listing Origin.
	Origin string
	// Surface is set when Origin is one of FLEET_ADMIN_ORIGINS, our own app
	// (docs/adr/0082 §7): an admin there reads and answers cards, nothing
	// else, and answers every option in place (amended 2026-12-08).
	Surface bool
}

// Admin is a member in platform-admins on this request's cookie, calling
// from the console, never from an island.
func (p Principal) Admin() bool {
	return p.Member != nil && p.Origin == "" && auth.AdminOnly(*p.Member)
}

// AnswersCards is an admin in the console or on a surface (docs/adr/0082 §7).
func (p Principal) AnswersCards() bool {
	return p.Member != nil && (p.Origin == "" || p.Surface) && auth.AdminOnly(*p.Member)
}

type principalKey struct{}

func withPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// FromContext is the request's principal. Every handler refuses without one.
func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

var errNoPrincipal = errors.New("no caller identity")

// access is one method's row in the table (docs/adr/0066 §4): which
// principals may call it at all. Per-definition and per-session decisions
// are the handler's.
type access struct{ member, client bool }

// table fails closed: a method missing from it is refused, and
// TestAuthzTable_CoversEveryMethod fails when the proto gains one.
var table = map[string]access{
	agentfleetv1connect.AgentServiceListDefinitionsProcedure:     {member: true, client: true},
	agentfleetv1connect.AgentServiceListThreadsProcedure:         {member: true, client: true},
	agentfleetv1connect.AgentServiceCreateThreadProcedure:        {member: true},
	agentfleetv1connect.AgentServicePostMessageProcedure:         {member: true},
	agentfleetv1connect.AgentServiceGetTranscriptProcedure:       {member: true, client: true},
	agentfleetv1connect.AgentServiceStreamTranscriptProcedure:    {member: true, client: true},
	agentfleetv1connect.AgentServiceRespondToPermissionProcedure: {member: true, client: true},
	agentfleetv1connect.AgentServiceAnswerQuestionProcedure:      {member: true, client: true},
	agentfleetv1connect.AgentServiceApprovePlanProcedure:         {member: true, client: true},
	agentfleetv1connect.AgentServiceListDecisionsProcedure:       {member: true, client: true},
	agentfleetv1connect.AgentServiceGetDecisionProcedure:         {member: true, client: true},
	agentfleetv1connect.AgentServiceAnswerDecisionProcedure:      {member: true, client: true},
	agentfleetv1connect.AgentServiceWatchDecisionsProcedure:      {member: true, client: true},
	agentfleetv1connect.AgentServiceSetConfigProcedure:           {member: true, client: true},
	agentfleetv1connect.AgentServiceStopProcedure:                {member: true, client: true},
	agentfleetv1connect.AgentServiceGetStatusProcedure:           {member: true, client: true},
	agentfleetv1connect.AgentServiceOpenProcedure:                {client: true},
	agentfleetv1connect.AgentServiceCloseThreadProcedure:         {client: true},
	agentfleetv1connect.AgentServiceInvokeProcedure:              {client: true},
	agentfleetv1connect.AgentServiceWaitForResultProcedure:       {client: true},
	agentfleetv1connect.AgentServicePostToCharacterProcedure:     {member: true},
	agentfleetv1connect.AgentServiceWatchSpeechProcedure:         {member: true},
	// The character API (docs/adr/0084 amendment A1): owner only. {member} keeps the game server's bearer out; the
	// handler refuses all but an admin on the console or an admin origin (ownerOnly).
	agentfleetv1connect.AgentServiceListCharactersProcedure:       {member: true},
	agentfleetv1connect.AgentServiceWatchCharactersProcedure:      {member: true},
	agentfleetv1connect.AgentServiceStartCharacterProcedure:       {member: true},
	agentfleetv1connect.AgentServiceStopCharacterProcedure:        {member: true},
	agentfleetv1connect.AgentServiceReadCharacterThreadProcedure:  {member: true},
	agentfleetv1connect.AgentServiceWatchCharacterThreadProcedure: {member: true},
	agentfleetv1connect.AgentServiceCloseCharacterThreadProcedure: {member: true},
	agentfleetv1connect.AgentServiceCreateCharacterProcedure:      {member: true},
	agentfleetv1connect.AgentServiceUpdateCharacterProcedure:      {member: true},
	agentfleetv1connect.AgentServiceDeleteCharacterProcedure:      {member: true},
	agentfleetv1connect.AgentServiceArchiveCharacterProcedure:     {member: true},
}

// surfaceCalls are all a surface may call (docs/adr/0082 §7, docs/adr/0084 §7).
var surfaceCalls = []string{
	agentfleetv1connect.AgentServiceListDecisionsProcedure,
	agentfleetv1connect.AgentServiceGetDecisionProcedure,
	agentfleetv1connect.AgentServiceWatchDecisionsProcedure,
	agentfleetv1connect.AgentServiceAnswerDecisionProcedure,
	// The game channel (docs/adr/0084 §7): the owner talks to characters and hears them from an admin origin.
	agentfleetv1connect.AgentServicePostToCharacterProcedure,
	agentfleetv1connect.AgentServiceWatchSpeechProcedure,
	// The character API (docs/adr/0084 amendment A1), the owner's from the game.
	agentfleetv1connect.AgentServiceListCharactersProcedure,
	agentfleetv1connect.AgentServiceWatchCharactersProcedure,
	agentfleetv1connect.AgentServiceStartCharacterProcedure,
	agentfleetv1connect.AgentServiceStopCharacterProcedure,
	agentfleetv1connect.AgentServiceReadCharacterThreadProcedure,
	agentfleetv1connect.AgentServiceWatchCharacterThreadProcedure,
	agentfleetv1connect.AgentServiceCloseCharacterThreadProcedure,
	agentfleetv1connect.AgentServiceCreateCharacterProcedure,
	agentfleetv1connect.AgentServiceUpdateCharacterProcedure,
	agentfleetv1connect.AgentServiceDeleteCharacterProcedure,
	agentfleetv1connect.AgentServiceArchiveCharacterProcedure,
}

func allowed(procedure string, p Principal) bool {
	a, ok := table[procedure]
	if !ok || (p.Surface && !slices.Contains(surfaceCalls, procedure)) {
		return false
	}
	return (p.Member != nil && a.member) || (p.Client != "" && a.client)
}

// MemberInterceptor is the :8080 listener's: the principal is the cookie
// identity auth's ConnectInterceptor established, and a cookie without a
// stable sub is refused so the widget logs in again (docs/adr/0066 §2).
// It must run after that interceptor.
//
// The request's Origin (docs/adr/0068): absent or fleetOrigin is the
// console; one of embedOrigins() is an island, member rights only; anything
// else, "null" included, is refused. One of adminOrigins is a surface
// (docs/adr/0082 §7), never an island, even when a definition lists it. The CORS layer refuses those first;
// this is the second layer.
//
// devOrigins pass as the fleet's own (admin rights for an admin). Only set with the gate off (config refuses
// FLEET_DEV_ORIGINS otherwise), where the caller is the dev identity anyway.
func MemberInterceptor(fleetOrigin string, embedOrigins func() []string, adminOrigins []string, devOrigins ...string) connect.Interceptor {
	return memberAuth{fleet: fleetOrigin, embed: embedOrigins, admin: adminOrigins, dev: devOrigins}
}

type memberAuth struct {
	fleet string
	embed func() []string
	admin []string
	dev   []string
}

var errOrigin = errors.New("calls from this origin are not accepted")

func (m memberAuth) principal(ctx context.Context, procedure string, h http.Header) (context.Context, error) {
	id, ok := auth.FromContext(ctx)
	if !ok || id.Sub == "" {
		return nil, errkeys.Connect(connect.CodeUnauthenticated, errkeys.KeyInternal, errNoPrincipal)
	}
	p := Principal{Member: &id}
	if o := h.Get("Origin"); o != "" && o != m.fleet && !slices.Contains(m.dev, o) {
		if slices.Contains(m.admin, o) {
			p.Surface = true
		} else if m.embed == nil || !slices.Contains(m.embed(), o) {
			slog.WarnContext(ctx, "agentsvc: refused origin", "email", id.Email, "origin", o, "procedure", procedure)
			return nil, errkeys.Connect(connect.CodePermissionDenied, errkeys.KeyInternal, errOrigin)
		}
		p.Origin = o
	}
	if !allowed(procedure, p) {
		slog.WarnContext(ctx, "agentsvc: refused member call", "email", id.Email, "procedure", procedure)
		return nil, errkeys.Connect(connect.CodePermissionDenied, errkeys.KeyInternal, errors.New("not available to members"))
	}
	return withPrincipal(ctx, p), nil
}

func (m memberAuth) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		ctx, err := m.principal(ctx, req.Spec().Procedure, req.Header())
		if err != nil {
			return nil, err
		}
		return next(ctx, req)
	}
}

func (memberAuth) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (m memberAuth) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		ctx, err := m.principal(ctx, conn.Spec().Procedure, conn.RequestHeader())
		if err != nil {
			return err
		}
		return next(ctx, conn)
	}
}
