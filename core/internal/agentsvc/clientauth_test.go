package agentsvc

import (
	"net/http"
	"strings"
	"testing"

	"github.com/MohammadBnei/agent-fleet/core/internal/definitions"
	"github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1/agentfleetv1connect"
)

// docs/adr/0066 §3: a bearer names exactly one enabled client; a short or
// unset token disables its client, never opens it; an in-process client
// (no tokenRef) never matches; two comma-separated tokens both work.
func TestClientAuth_Match(t *testing.T) {
	tokA, tokA2, tokB := strings.Repeat("a", 32), strings.Repeat("c", 40), strings.Repeat("b", 32)
	env := map[string]string{
		"FLEET_CLIENT_TOKEN_A":     tokA + "," + tokA2,
		"FLEET_CLIENT_TOKEN_B":     tokB,
		"FLEET_CLIENT_TOKEN_SHORT": "tooshort",
	}
	c := &clientAuth{getenv: func(k string) string { return env[k] }, clients: func() []definitions.Client {
		return []definitions.Client{
			{Name: "a", Spec: definitions.ClientSpec{TokenRef: "FLEET_CLIENT_TOKEN_A"}},
			{Name: "b", Spec: definitions.ClientSpec{TokenRef: "FLEET_CLIENT_TOKEN_B"}},
			{Name: "short", Spec: definitions.ClientSpec{TokenRef: "FLEET_CLIENT_TOKEN_SHORT"}},
			{Name: "unset", Spec: definitions.ClientSpec{TokenRef: "FLEET_CLIENT_TOKEN_UNSET"}},
			{Name: "bridge"},
		}
	}}
	h := func(v string) http.Header { return http.Header{"Authorization": {v}} }
	for _, tc := range []struct{ auth, want string }{
		{"Bearer " + tokA, "a"},
		{"Bearer " + tokA2, "a"},
		{"Bearer " + tokB, "b"},
		{"Bearer tooshort", ""},
		{"Bearer ", ""},
		{"", ""},
		{tokA, ""},
		{"Bearer " + tokA + "x", ""},
	} {
		if got, _ := c.match(h(tc.auth)); got.Name != tc.want {
			t.Errorf("match(%q) = %q, want %q", tc.auth, got.Name, tc.want)
		}
	}
}

// docs/adr/0089 §2: a client with answers: none may not answer the gates on
// its own runs; every other client call, Stop included, still passes, and a
// client without the field answers as before.
func TestClientAuth_AnswersNone(t *testing.T) {
	tokF, tokG := strings.Repeat("f", 32), strings.Repeat("g", 32)
	env := map[string]string{"TOK_F": tokF, "TOK_G": tokG}
	c := &clientAuth{getenv: func(k string) string { return env[k] }, clients: func() []definitions.Client {
		return []definitions.Client{
			{Name: "foreman", Spec: definitions.ClientSpec{TokenRef: "TOK_F", Answers: definitions.AnswersNone}},
			{Name: "game", Spec: definitions.ClientSpec{TokenRef: "TOK_G"}},
		}
	}}
	call := func(tok, proc string) error {
		_, err := c.principal(t.Context(), proc, http.Header{"Authorization": {"Bearer " + tok}})
		return err
	}
	// Named here, not read from answerCalls, so dropping one from the code fails the test.
	for _, proc := range []string{
		agentfleetv1connect.AgentServiceRespondToPermissionProcedure,
		agentfleetv1connect.AgentServiceAnswerQuestionProcedure,
		agentfleetv1connect.AgentServiceApprovePlanProcedure,
		agentfleetv1connect.AgentServiceAnswerDecisionProcedure,
		agentfleetv1connect.AgentServiceSetConfigProcedure,
	} {
		if call(tokF, proc) == nil {
			t.Errorf("foreman %s: allowed, want refused", proc)
		}
		if err := call(tokG, proc); err != nil {
			t.Errorf("game %s: %v, want allowed", proc, err)
		}
	}
	for _, proc := range []string{
		agentfleetv1connect.AgentServiceInvokeProcedure,
		agentfleetv1connect.AgentServiceWaitForResultProcedure,
		agentfleetv1connect.AgentServiceStopProcedure,
		agentfleetv1connect.AgentServiceGetTranscriptProcedure,
	} {
		if err := call(tokF, proc); err != nil {
			t.Errorf("foreman %s: %v, want allowed", proc, err)
		}
	}
}
