//go:build integration

package dashboard

import (
	"context"
	"net"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"

	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
	"github.com/MohammadBnei/agent-fleet/core/internal/decisions"
	"github.com/MohammadBnei/agent-fleet/core/internal/provisionerclient"
	"github.com/MohammadBnei/agent-fleet/core/internal/repos"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
)

// slowDyingProvisioner refuses the first creates as "still running" (the old Job is terminating and ListWorkerPods
// hides it), then lets one through, as the old pod finally goes.
type slowDyingProvisioner struct {
	agentfleetv1.UnimplementedProvisionerServiceServer
	mu       sync.Mutex
	refuse   int
	teardown int
	created  []string // trust set of each create that succeeded
}

func (p *slowDyingProvisioner) CreateWorkerPod(_ context.Context, req *agentfleetv1.CreateWorkerPodRequest) (*agentfleetv1.CreateWorkerPodResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.refuse > 0 {
		p.refuse--
		return nil, status.Error(codes.FailedPrecondition, "a worker pod is still running for this session")
	}
	p.created = append(p.created, req.GetTrustSet())
	return &agentfleetv1.CreateWorkerPodResponse{PodName: "worker-new"}, nil
}

func (p *slowDyingProvisioner) TearDownSession(context.Context, *agentfleetv1.TearDownSessionRequest) (*agentfleetv1.TearDownSessionResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.teardown++
	return &agentfleetv1.TearDownSessionResponse{TornDown: true}, nil
}

func (p *slowDyingProvisioner) ListWorkerPods(context.Context, *agentfleetv1.ListWorkerPodsRequest) (*agentfleetv1.ListWorkerPodsResponse, error) {
	return &agentfleetv1.ListWorkerPodsResponse{}, nil
}

func newRaiseServer(t *testing.T, prov *slowDyingProvisioner) (*Server, *sessions.Store, string, func(string) string) {
	t.Helper()
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	agentfleetv1.RegisterProvisionerServiceServer(gs, prov)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	pc, err := provisionerclient.New(lis.Addr().String(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	store := sessions.NewStore(pool)
	s := &Server{sessions: store, repos: repos.NewStore(pool), transcr: transcript.NewPostgresStore(pool, decisions.OnAppend), e2e: pc, caps: sessions.Caps{MaxLive: 5}}
	if _, err := pool.Exec(ctx, `INSERT INTO repos (name, url) VALUES ('infra', 'https://git.example.invalid/owner/infra.git')`); err != nil {
		t.Fatal(err)
	}
	id, err := store.Create(ctx, sessions.CreateParams{Repo: "infra", TrustSet: "AB"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET pod_phase = 'POD_PHASE_RUNNING' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	phase := func(id string) string {
		g, _ := store.Get(ctx, id)
		if g.PodPhase == nil {
			return ""
		}
		return *g.PodPhase
	}
	return s, store, id, phase
}

// The old pod is slow to exit: the first warm after the takeDown is refused "still running". That pod is the OLD one
// (read vault) and is not a warm: the raise tears it down again and warms a new pod on AC.
func TestRaiseTrust_OldPodSlowToExitStillGetsANewPodOnTheRaisedSet(t *testing.T) {
	prov := &slowDyingProvisioner{refuse: 1}
	s, store, id, _ := newRaiseServer(t, prov)
	if err := s.RaiseTrust(context.Background(), id, "card-1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.Get(context.Background(), id); got.TrustSet != "AC" {
		t.Fatalf("set %q, want AC", got.TrustSet)
	}
	if len(prov.created) != 1 || prov.created[0] != "AC" {
		t.Fatalf("pods created: %v, want one on AC", prov.created)
	}
	if prov.teardown != 2 {
		t.Fatalf("teardowns %d, want 2 (the second for the old pod the refused warm found)", prov.teardown)
	}
}

// The old pod never goes: the raise fails loudly and leaves the session re-warmable, not stuck on a live phase.
func TestRaiseTrust_OldPodNeverGoesLeavesSessionReWarmable(t *testing.T) {
	prov := &slowDyingProvisioner{refuse: 100}
	s, _, id, phase := newRaiseServer(t, prov)
	if err := s.RaiseTrust(context.Background(), id, "card-1"); err == nil {
		t.Fatal("a raise with the old pod still up reported success")
	}
	if got := phase(id); got != "POD_PHASE_TERMINATED" {
		t.Fatalf("phase %q, want TERMINATED so the next message warms", got)
	}
}
