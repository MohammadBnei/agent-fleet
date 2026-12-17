package agentsvc

import (
	"testing"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

func TestInvokeHashes(t *testing.T) {
	m := func(in, actor string) *agentfleetv1.InvokeRequest {
		return &agentfleetv1.InvokeRequest{Role: "dev", Repo: "r", Input: in, Actor: actor}
	}
	if h := invokeHashes(m("i", "x")); len(h) != 1 {
		t.Fatalf("one shape only: %v", h)
	}
	// the ambiguity the fixed slot removes: input "i\x00a" with no actor vs input "i" with actor "a"
	if invokeHashes(m("i\x00a", ""))[0] == invokeHashes(m("i", "a"))[0] {
		t.Fatal("input/actor boundary is ambiguous")
	}
}
