//go:build integration

package dashboard

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
	"github.com/MohammadBnei/agent-fleet/core/internal/decisions"
	"github.com/MohammadBnei/agent-fleet/core/internal/provisionerclient"
	"github.com/MohammadBnei/agent-fleet/core/internal/repos"
	"github.com/MohammadBnei/agent-fleet/core/internal/roles"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// fakeProvisioner records pod creates.
type fakeProvisioner struct {
	agentfleetv1.UnimplementedProvisionerServiceServer
	mu sync.Mutex
	// noGenome is a provisioner from before docs/adr/0063: it drops the
	// request's context packs and does not confirm them.
	noGenome bool
	// dropsCharacter is a provisioner from before ADR-0091 step 6b-1: it ignores the request's character and does not
	// confirm it.
	dropsCharacter bool
	// createErr fails the create AFTER recording it: the Job may exist.
	createErr error
	// onCreate runs inside the create (a caller going away mid-call).
	onCreate    func()
	teardownErr error
	creates     []*agentfleetv1.CreateWorkerPodRequest
	teardowns   []string
}

func (p *fakeProvisioner) CreateWorkerPod(_ context.Context, req *agentfleetv1.CreateWorkerPodRequest) (*agentfleetv1.CreateWorkerPodResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.creates = append(p.creates, req)
	if p.onCreate != nil {
		p.onCreate()
	}
	if p.createErr != nil {
		return nil, p.createErr
	}
	return &agentfleetv1.CreateWorkerPodResponse{PodName: "worker-test", GenomeApplied: !p.noGenome,
		CharacterApplied: req.GetCharacter() != "" && !p.dropsCharacter}, nil
}

func (p *fakeProvisioner) TearDownSession(_ context.Context, req *agentfleetv1.TearDownSessionRequest) (*agentfleetv1.TearDownSessionResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.teardowns = append(p.teardowns, req.GetSessionId())
	return &agentfleetv1.TearDownSessionResponse{}, p.teardownErr
}

func (p *fakeProvisioner) set(f func(*fakeProvisioner)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f(p)
}

func (p *fakeProvisioner) createCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.creates)
}

func newServerPool(t *testing.T) (*Server, *fakeProvisioner, *sessions.Store, *pgxpool.Pool) {
	t.Helper()
	pool := dbtest.NewPool(t)
	prov := &fakeProvisioner{}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	agentfleetv1.RegisterProvisionerServiceServer(gs, prov)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	client, err := provisionerclient.New(lis.Addr().String(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	store := sessions.NewStore(pool)
	s := &Server{sessions: store, repos: repos.NewStore(pool), transcr: transcript.NewPostgresStore(pool, decisions.OnAppend), e2e: client,
		caps: sessions.Caps{MaxLive: 5, MaxAgent: 5}}
	return s, prov, store, pool
}

func code(err error) connect.Code {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Code()
	}
	return connect.CodeUnknown
}

// newRole is a role session on a repo, the shape every agent session has (docs/adr/0091 §1).
func newRole(t *testing.T, store *sessions.Store) string {
	t.Helper()
	spec, sha, err := roles.Spec(roles.Dev, "dream-analyst", "", "BC", "resident")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := protojson.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	id, err := store.Create(context.Background(), sessions.CreateParams{TrustSet: "BC", Repo: "dream-analyst", Role: roles.Dev, AgentSpec: raw, AgentSpecSHA: sha})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func newServer(t *testing.T) (*Server, *fakeProvisioner, *sessions.Store) {
	t.Helper()
	s, prov, store, _ := newServerPool(t)
	return s, prov, store
}
