package mcpserver

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
	"github.com/MohammadBnei/agent-fleet/sidecar/internal/coreclient"
)

type specServer struct {
	agentfleetv1.UnimplementedCoreServiceServer
	mu    sync.Mutex
	reads int
	hang  bool
}

func (s *specServer) GetSession(ctx context.Context, _ *agentfleetv1.GetSessionRequest) (*agentfleetv1.GetSessionResponse, error) {
	s.mu.Lock()
	s.reads++
	hang := s.hang
	s.mu.Unlock()
	if hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &agentfleetv1.GetSessionResponse{AgentSpec: &agentfleetv1.AgentSpec{SidecarTools: []string{"arrange"}}}, nil
}

func specClient(t *testing.T, s *specServer) *coreclient.Client {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	agentfleetv1.RegisterCoreServiceServer(gs, s)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	c, err := coreclient.New(lis.Addr().String(), "s1", "l1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// The spec is pinned for the session: a read that worked is kept, so a call does not ask core again.
func TestGrantedByReadsOnce(t *testing.T) {
	s := &specServer{}
	c := specClient(t, s)
	arrange, show := grantedBy(c, "arrange"), grantedBy(c, "show")
	for i := 0; i < 3; i++ {
		if !arrange(context.Background()) || show(context.Background()) {
			t.Fatal("arrange is granted and show is not")
		}
	}
	if s.reads != 2 {
		t.Errorf("core was asked %d times, want once per tool (2)", s.reads)
	}
}

// A core that never answers cannot hold a call for ever: the read stops at specFetchTimeout and refuses, and is
// tried again on the next call.
func TestGrantedByIsBounded(t *testing.T) {
	s := &specServer{hang: true}
	c := specClient(t, s)
	g := grantedBy(c, "arrange")
	start := time.Now()
	if g(context.Background()) {
		t.Fatal("an unread spec granted the tool")
	}
	if d := time.Since(start); d > specFetchTimeout+2*time.Second {
		t.Errorf("the read took %v", d)
	}
	s.mu.Lock()
	s.hang = false
	s.mu.Unlock()
	if !g(context.Background()) {
		t.Error("a failed read was kept: the next call must ask again")
	}
}
