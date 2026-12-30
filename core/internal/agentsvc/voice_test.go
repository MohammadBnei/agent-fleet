package agentsvc

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/dashboard"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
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

// The voice reads every log and holds set AB, so a client's call (Open, Invoke, spawn: the call's own set, BC) may not name
// it, with a gateway model or without; only the owner's Mac may. The owner's land starts it from its characters row,
// which does not pass through resolveTarget: the row is accepted, takes set AB and builds the voice's spec.
func TestVoiceStartsFromARowNotAClientCall(t *testing.T) {
	s := &Server{}
	for _, client := range []string{"foreman", "ukubi-game", "game", "bridge"} {
		for _, model := range []string{"", "kimi-k2-7-code"} {
			_, err := s.resolveTarget(context.Background(), Principal{Client: client}, "voice", "r", model, "BC", "standing", false)
			if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "characters row") {
				t.Errorf("%s with model %q: %v", client, model, err)
			}
		}
	}
	if _, err := s.resolveTarget(context.Background(), Principal{Client: "foreman"}, "dev", "r", "kimi-k2-7-code", "BC", "standing", false); err != nil {
		t.Errorf("another role is unchanged: %v", err)
	}
	// the owner's path: the row, its spec and its set
	if _, err := s.characterRow(context.Background(), "land-voice", "voice", "r", "", "claude-opus-5-5", nil); err != nil && strings.Contains(err.Error(), "characters row") {
		t.Errorf("a voice row is refused: %v", err)
	}
	raw, _, model, err := dashboard.CharacterSpec(sessions.CharacterRow{Name: "land-voice", Role: "voice", Repo: "r", Model: "claude-opus-5-5"})
	if err != nil || model != "claude-opus-5-5" || !strings.Contains(string(raw), "view_logs") {
		t.Errorf("the voice row's spec: %v %s", err, raw)
	}
}
