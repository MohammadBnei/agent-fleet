//go:build integration

package coreserver

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
	"github.com/MohammadBnei/agent-fleet/core/internal/provisionerclient"
	"github.com/MohammadBnei/agent-fleet/core/internal/roles"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

func roleSession(t *testing.T, store *sessions.Store, role string) string {
	t.Helper()
	spec, sha, err := roles.Spec(role, "agent-fleet", "", "BC", "resident")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := protojson.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	id, err := store.Create(context.Background(), sessions.CreateParams{TrustSet: "BC", Repo: "agent-fleet", Role: role, AgentSpec: raw, AgentSpecSHA: sha})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// ADR-0091 §7: a role session's spec and sha are the ones stored at create. A release that changes a preset moves
// nothing for it, and the spec gate keeps comparing against the stored sha.
func TestRoleSessionSpecIsStored(t *testing.T) {
	ctx := context.Background()
	store := sessions.NewStore(dbtest.NewPool(t))
	s := &Server{sessions: store}
	id := roleSession(t, store, roles.Dev)
	_, want, _ := roles.Spec(roles.Dev, "agent-fleet", "", "BC", "resident")

	spec, sha, err := s.agentSpecOf(ctx, id)
	if err != nil || sha != want || spec.GetSystemPromptAppend() == "" {
		t.Fatalf("stored spec: sha %q want %q, err %v", sha, want, err)
	}
	if err := s.requireSpecApplied(ctx, id, want); err != nil {
		t.Fatalf("the worker's echo of the stored sha passes the gate: %v", err)
	}
	if err := s.requireSpecApplied(ctx, id, "other"); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a stale sha is refused: %v", err)
	}
}

// submit_review is in a reviewer's stored spec only, and a dev session may not post a verdict.
func TestRoleSubmitReview(t *testing.T) {
	ctx := context.Background()
	store := sessions.NewStore(dbtest.NewPool(t))
	s := &Server{sessions: store, provisioner: new(provisionerclient.Client)}
	dev, rev := roleSession(t, store, roles.Dev), roleSession(t, store, roles.Reviewer)
	if spec, _, _ := s.agentSpecOf(ctx, dev); containsTool(spec, "submit_review") {
		t.Error("a dev spec has no submit_review")
	}
	if spec, _, _ := s.agentSpecOf(ctx, rev); !containsTool(spec, "submit_review") {
		t.Error("a reviewer spec has submit_review")
	}
	_, err := s.SubmitReview(ctx, &agentfleetv1.SubmitReviewRequest{SessionId: dev, Repo: "o/r", Pr: 1,
		HeadSha: "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1", Verdict: "approve", Body: "ok"})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("SubmitReview on a dev role session: %v", err)
	}
}

func containsTool(spec *agentfleetv1.AgentSpec, tool string) bool {
	for _, t := range spec.GetSidecarTools() {
		if t == tool {
			return true
		}
	}
	return false
}
