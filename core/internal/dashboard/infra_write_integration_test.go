//go:build integration

package dashboard

import (
	"context"
	"testing"

	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
)

type fakePods struct{ down []string }

func (f *fakePods) TearDownWorker(_ context.Context, id string) error {
	f.down = append(f.down, id)
	return nil
}
func (f *fakePods) ListWorkerPods(context.Context) (map[string]string, error) { return nil, nil }

// docs/adr/0091 §2: the switch going OFF takes down the live write pods on infra-bootstrap and nothing else.
func TestEndInfraWriters(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := sessions.NewStore(pool)
	if _, err := pool.Exec(ctx, `INSERT INTO repos (name, url) VALUES ('infra-bootstrap', 'https://git.example/o/infra-bootstrap.git'), ('notes', 'https://git.example/o/notes.git') ON CONFLICT (name) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	mk := func(repo, set, role string, live bool) string {
		p := sessions.CreateParams{Repo: repo, TrustSet: set}
		if role != "" {
			p.Role, p.AgentSpec, p.AgentSpecSHA = role, []byte("{}"), "sha"
		}
		id, err := store.Create(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		phase := "POD_PHASE_TERMINATED"
		if live {
			phase = "POD_PHASE_RUNNING"
		}
		if err := store.SetPodPhase(ctx, id, phase, ""); err != nil {
			t.Fatal(err)
		}
		return id
	}
	writer := mk("infra-bootstrap", "BC", "", true)
	mk("infra-bootstrap", "AB", "", true)         // read vault already
	mk("infra-bootstrap", "BC", "reviewer", true) // reviewer is read
	mk("infra-bootstrap", "BC", "", false)        // no pod
	mk("notes", "BC", "", true)                   // another repo
	pods := &fakePods{}
	s := &Server{}
	if n := s.endInfraWriters(ctx, store, pods, nil); n != 1 || len(pods.down) != 1 || pods.down[0] != writer {
		t.Fatalf("ended %d, down %v, want only %s", n, pods.down, writer)
	}
}
