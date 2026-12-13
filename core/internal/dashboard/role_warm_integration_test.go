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

// docs/adr/0091 §4, step 6a: an owner's @reviewer opens a reviewer role session with set BC. Its warm names the role and
// that set to the provisioner, which picks the read vault for a reviewer whatever its set (provisioner
// TestCreateWorkerPod_VaultFollowsTheTrustSet: "reviewer with BC reads" ownerread-...). The spec holds submit_review.
func TestWarmIfIdle_ReviewerRoleWarmsForTheReadVault(t *testing.T) {
	ctx := context.Background()
	s, prov, _, store := newDefinitionsServer(t)
	spec, sha, err := roles.Spec(roles.Reviewer, "agent-fleet", "", "BC", "resident")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(spec.GetSidecarTools(), "submit_review") {
		t.Fatalf("a reviewer role is not offered submit_review: %v", spec.GetSidecarTools())
	}
	raw, err := protojson.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	id, err := store.Create(ctx, sessions.CreateParams{TrustSet: "BC", Repo: "agent-fleet", Role: roles.Reviewer, AgentSpec: raw, AgentSpecSHA: sha})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.WarmIfIdle(ctx, id); err != nil {
		t.Fatal(err)
	}
	prov.mu.Lock()
	defer prov.mu.Unlock()
	if len(prov.creates) != 1 || prov.creates[0].GetRole() != roles.Reviewer || prov.creates[0].GetTrustSet() != "BC" {
		t.Fatalf("warm: %+v", prov.creates)
	}
}
