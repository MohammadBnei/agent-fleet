//go:build integration

package coreserver

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"

	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
	"github.com/MohammadBnei/agent-fleet/core/internal/decisions"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
)

// docs/adr/0082 §6: only an open session whose preset grants draft_card drafts, and the card it drafts is an open
// decision in its own thread. docs/adr/0091 §1: a session with no preset is judged by the console preset, which lists
// draft_card — a card is a session asking the owner a question, not an effect on the fleet.
func TestDraftCard_GrantedByThePreset(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := sessions.NewStore(pool)
	carder := roleWithTools(t, store, "draft_card")
	quiet := roleWithTools(t, store, "send_message")
	repo, _ := store.Create(ctx, sessions.CreateParams{TrustSet: "BC", Repo: "r"})

	dec := decisions.NewStore(pool)
	tr := transcript.NewPostgresStore(pool, decisions.OnAppend)
	s := &Server{sessions: store, transcr: tr}
	req := func(id string) *agentfleetv1.DraftCardRequest {
		return &agentfleetv1.DraftCardRequest{SessionId: id, Ask: "Merge it?",
			Subject: &agentfleetv1.CardSubject{Repo: "o/r", Kind: "pr", Number: 7},
			Options: []*agentfleetv1.CardOption{
				{Label: "Yes", Effect: &agentfleetv1.CardEffect{Verb: "handoff"}, Reversible: "yes"},
				{Label: "No", Effect: &agentfleetv1.CardEffect{Verb: "handoff"}, Reversible: "yes"},
			}}
	}
	if _, err := s.DraftCard(ctx, req(carder)); status.Code(err) != codes.Unavailable {
		t.Fatalf("no decisions wired: %v", err)
	}
	s.SetDecisions(dec)
	if _, err := s.DraftCard(ctx, req(quiet)); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a preset without the tool drafted: %v", err)
	}
	if _, err := s.DraftCard(ctx, req(repo)); err != nil {
		t.Fatalf("a session with no preset drafted: %v", err)
	}
	res, err := s.DraftCard(ctx, req(carder))
	if err != nil || res.GetDecisionId() == "" || res.GetExpiresAt() == "" {
		t.Fatalf("granted: %v %v", res, err)
	}
	r, err := dec.Get(ctx, res.GetDecisionId())
	if err != nil || r.Kind != decisions.Card || r.State != decisions.Open || r.SessionID != carder {
		t.Fatalf("the card's decision: %+v %v", r, err)
	}
	bad := req(carder)
	bad.Options = bad.Options[:1]
	if _, err := s.DraftCard(ctx, bad); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("one option: %v", err)
	}
	if err := store.Archive(ctx, carder); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DraftCard(ctx, req(carder)); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("an archived session drafted: %v", err)
	}
}
