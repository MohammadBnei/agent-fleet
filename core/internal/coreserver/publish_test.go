//go:build integration

package coreserver

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"

	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
)

// docs/adr/0078 §8: only an open session whose preset grants publish_event publishes, and core passes on the
// caller's own name, never one the request names. docs/adr/0091 §1: a session with no preset is judged by the console
// preset, and publishes as console@<repo>.
func TestPublishEvent_GrantedByThePreset(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := sessions.NewStore(pool)
	pub := roleWithTools(t, store, "publish_event")
	quiet := roleWithTools(t, store, "send_message")
	repo, _ := store.Create(ctx, sessions.CreateParams{TrustSet: "BC", Repo: "r"})

	s := &Server{sessions: store}
	req := func(id string) *agentfleetv1.PublishEventRequest {
		return &agentfleetv1.PublishEventRequest{SessionId: id, Type: "dev.bnei.agent.x", Subject: "s", Text: "t"}
	}
	if _, err := s.PublishEvent(ctx, req(pub)); status.Code(err) != codes.Unavailable {
		t.Fatalf("no bridge wired: %v", err)
	}
	var defs []string
	s.SetPublishFunc(func(_ context.Context, _, definition, _, _, _, _ string) (string, bool, int32, error) {
		defs = append(defs, definition)
		return "e1", true, 1, nil
	})
	if _, err := s.PublishEvent(ctx, req(quiet)); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a preset without the tool published: %v", err)
	}
	res, err := s.PublishEvent(ctx, req(pub))
	if err != nil || res.GetId() != "e1" || len(defs) != 1 || defs[0] != "dev@r" {
		t.Fatalf("granted: %v %v %v", res, err, defs)
	}
	if _, err := s.PublishEvent(ctx, req(repo)); err != nil {
		t.Fatalf("a session with no preset published: %v", err)
	}
	if len(defs) != 2 || defs[1] != "console@r" {
		t.Fatalf("a session with no preset publishes as console@repo: %v", defs)
	}
	if err := store.Archive(ctx, pub); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PublishEvent(ctx, req(pub)); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("an archived session published: %v", err)
	}
}
