package agentsvc

import (
	"context"
	"strings"
	"testing"
)

// ADR-0091 amendment 2026-12-25: a Claude model on a characters row is the voice's alone.
func TestCharacterRowClaudeIsTheVoicesAlone(t *testing.T) {
	s := &Server{}
	for _, role := range []string{"dev", "reviewer", "ops"} {
		if _, err := s.characterRow(context.Background(), "x", role, "r", "", "claude-sonnet-5", nil); err == nil || !strings.Contains(err.Error(), "only the voice") {
			t.Errorf("%s takes a Claude model: %v", role, err)
		}
	}
	// The voice passes the model rule and stops later, at the repo check of a Server with no opener.
	if _, err := s.characterRow(context.Background(), "x", "voice", "r", "", "claude-sonnet-5", nil); err == nil || strings.Contains(err.Error(), "only the voice") {
		t.Errorf("the voice is refused its model: %v", err)
	}
	if _, err := s.characterRow(context.Background(), "x", "voice", "r", "", "gpt-9", nil); err == nil {
		t.Error("a model outside the ceiling is refused")
	}
}

// No client but the Mac names a Claude model through the voice by default.
func TestVoiceThroughAClientIsGatewayOnlyUnlessMac(t *testing.T) {
	s := &Server{}
	if _, err := s.resolveTarget(context.Background(), Principal{Client: "ukubi-game"}, "voice", "r", "", "BC", "standing", false); err == nil {
		t.Error("ukubi-game named a Claude model through the voice")
	}
	if _, err := s.resolveTarget(context.Background(), Principal{Client: claudeClient}, "voice", "r", "", "BC", "standing", false); err != nil {
		t.Errorf("the Mac: %v", err)
	}
}
