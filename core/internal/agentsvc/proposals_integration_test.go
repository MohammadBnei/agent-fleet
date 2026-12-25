//go:build integration

package agentsvc

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
)

// The game reads the proposals of a character whose row has the role voice, and of no other.
func TestProposalsOnlyReadsTheVoice(t *testing.T) {
	ctx := context.Background()
	store := sessions.NewStore(dbtest.NewPool(t))
	for _, r := range []sessions.CharacterRow{
		{Name: "land-voice", Role: "voice", Repo: "notes", Persona: []byte("{}"), CreatedBy: "root"},
		{Name: "ada", Role: "dev", Repo: "notes", Persona: []byte("{}"), CreatedBy: "root"},
	} {
		if err := store.CreateCharacterRow(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{sessions: store}
	game := Principal{Client: "ukubi-game"}
	if err := s.proposalsOnly(ctx, game, "land-voice"); err != nil {
		t.Errorf("the voice: %v", err)
	}
	if err := s.proposalsOnly(ctx, Principal{Client: "game"}, "land-voice"); err != nil {
		t.Errorf("the voice, on kind: %v", err)
	}
	if err := s.proposalsOnly(ctx, game, "ada"); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("a dev character: %v", err)
	}
	if err := s.proposalsOnly(ctx, game, "ghost"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("no such character: %v", err)
	}
	if err := s.proposalsOnly(ctx, Principal{Client: "bridge"}, "land-voice"); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("another client: %v", err)
	}
}
