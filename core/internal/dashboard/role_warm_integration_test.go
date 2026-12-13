//go:build integration

package dashboard

import (
	"context"
	"slices"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/MohammadBnei/agent-fleet/core/internal/roles"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
)

// docs/adr/0091 §3: a role session on a cluster-access repo gets no tool key (the kubectl shim's), where a console
// session on the same repo still gets "cluster-access". The create carries the role for the provisioner.
func TestWarmIfIdle_RoleGetsNoToolKeys(t *testing.T) {
	ctx := context.Background()
	s, prov, _, store := newDefinitionsServer(t)
	spec, sha, err := roles.Spec(roles.Dev, "infra-bootstrap", "", "AB", "resident")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := protojson.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	role, err := store.Create(ctx, sessions.CreateParams{TrustSet: "AB", Repo: "infra-bootstrap", Role: roles.Dev, AgentSpec: raw, AgentSpecSHA: sha})
	if err != nil {
		t.Fatal(err)
	}
	console, err := store.Create(ctx, sessions.CreateParams{TrustSet: "BC", Repo: "infra-bootstrap"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{role, console} {
		if _, err := s.WarmIfIdle(ctx, id); err != nil {
			t.Fatalf("warm %s: %v", id, err)
		}
	}
	prov.mu.Lock()
	defer prov.mu.Unlock()
	if len(prov.creates) != 2 {
		t.Fatalf("creates: %d", len(prov.creates))
	}
	if r := prov.creates[0]; len(r.GetToolKeys()) != 0 || r.GetRole() != roles.Dev {
		t.Errorf("role pod: tool keys %v role %q, want none and dev", r.GetToolKeys(), r.GetRole())
	}
	// A set without C reaches the provisioner as is, which then picks the ownerread- vault (repoReadOnly).
	if r := prov.creates[0]; r.GetTrustSet() != "AB" {
		t.Errorf("role pod trust set %q, want AB", r.GetTrustSet())
	}
	if r := prov.creates[1]; !slices.Equal(r.GetToolKeys(), []string{"cluster-access"}) {
		t.Errorf("console pod on a cluster-access repo: tool keys %v", r.GetToolKeys())
	}
}
