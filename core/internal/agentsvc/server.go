package agentsvc

import (
	"context"
	"sync"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/dashboard"
	"github.com/MohammadBnei/agent-fleet/core/internal/decisions"
	"github.com/MohammadBnei/agent-fleet/core/internal/errkeys"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
	"github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1/agentfleetv1connect"
)

// Server implements AgentService. Methods not implemented yet answer
// Unimplemented through the embedded handler, behind the authz table.
type Server struct {
	agentfleetv1connect.UnimplementedAgentServiceHandler
	dash       console
	sessions   *sessions.Store
	transcr    transcript.Store
	hub        *dashboard.Hub
	decisions  *decisions.Store
	cardFx     CardEffects
	opener     sessionOpener
	speech     *speechHub
	spawnLocks sync.Map // character invoker -> *sync.Mutex, SpawnWorker's cap check and create
}

// console is the part of *dashboard.Server AgentService reuses, so every pod
// still goes through WarmIfIdle (docs/adr/0066 §8). An interface so a test
// can stand in for the warm, which needs a provisioner.
type console interface {
	// WarmIfIdle, SetMode and RememberGrant: what an answer does.
	decisions.Effects
	// WarmForAppend: every non-answer warm, which a parked run refuses
	// (docs/adr/0070 §6).
	WarmForAppend(ctx context.Context, sessionID string) (podName string, release func(), err error)
	CreateThread(ctx context.Context, title string, thread sessions.CreateParams) (*sessions.Session, error)
	ArchiveSession(ctx context.Context, req *connect.Request[agentfleetv1.ArchiveSessionRequest]) (*connect.Response[agentfleetv1.ArchiveSessionResponse], error)
	// ArchiveStoppedSession archives a session only while it is stopped (ArchiveCharacter's).
	ArchiveStoppedSession(ctx context.Context, id string) error
	SetPermissionMode(ctx context.Context, req *connect.Request[agentfleetv1.SetPermissionModeRequest]) (*connect.Response[agentfleetv1.SetPermissionModeResponse], error)
	StopSession(ctx context.Context, req *connect.Request[agentfleetv1.StopSessionRequest]) (*connect.Response[agentfleetv1.StopSessionResponse], error)
	// CheckCharacterName refuses a name a characters row may not take (a malformed one, a role's).
	CheckCharacterName(name string) error
	// The character API's lifecycle is the console's own (docs/adr/0084 amendment A4): one path, never a second.
	StartStanding(ctx context.Context, req *connect.Request[agentfleetv1.StartStandingRequest]) (*connect.Response[agentfleetv1.StartStandingResponse], error)
	StopStanding(ctx context.Context, req *connect.Request[agentfleetv1.StopStandingRequest]) (*connect.Response[agentfleetv1.StopStandingResponse], error)
	CloseStandingThread(ctx context.Context, req *connect.Request[agentfleetv1.CloseStandingThreadRequest]) (*connect.Response[agentfleetv1.CloseStandingThreadResponse], error)
}

var _ agentfleetv1connect.AgentServiceHandler = (*Server)(nil)

// NewServer reuses the console's server for creates and warms, so every pod
// still goes through WarmIfIdle (docs/adr/0066 §8).
func NewServer(dash *dashboard.Server, store *sessions.Store, transcr transcript.Store, hub *dashboard.Hub, decs *decisions.Store) *Server {
	s := &Server{sessions: store, transcr: transcr, hub: hub, decisions: decs, speech: newSpeechHub()}
	if dash != nil {
		s.dash, s.opener = dash, dash
	}
	return s
}

func principal(ctx context.Context) (Principal, error) {
	p, ok := FromContext(ctx)
	if !ok {
		return Principal{}, errkeys.Connect(connect.CodeUnauthenticated, errkeys.KeyInternal, errNoPrincipal)
	}
	return p, nil
}

// ListDefinitions answers empty: definitions are retired (docs/adr/0091 step 12). Empty, not Unimplemented, so an
// old client that still polls keeps working.
func (s *Server) ListDefinitions(ctx context.Context, _ *connect.Request[agentfleetv1.AgentServiceListDefinitionsRequest]) (*connect.Response[agentfleetv1.AgentServiceListDefinitionsResponse], error) {
	if _, err := principal(ctx); err != nil {
		return nil, err
	}
	return connect.NewResponse(&agentfleetv1.AgentServiceListDefinitionsResponse{}), nil
}
