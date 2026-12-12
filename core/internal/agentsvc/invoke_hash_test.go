package agentsvc

import (
	"slices"
	"testing"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

func TestInvokeHashes(t *testing.T) {
	m := func(in, actor string) *agentfleetv1.InvokeRequest {
		return &agentfleetv1.InvokeRequest{Definition: "d", Input: in, Actor: actor}
	}
	legacy := requestSHA("invoke", "d", "i")
	if h := invokeHashes(m("i", "")); !slices.Contains(h, legacy) || h[0] == legacy {
		t.Fatalf("no actor: stores the new shape, accepts legacy: %v", h)
	}
	if h := invokeHashes(m("i", "x")); slices.Contains(h, legacy) || len(h) != 1 {
		t.Fatalf("an actor never matches the legacy hash: %v", h)
	}
	// the ambiguity the fixed slot removes: input "i\x00a" with no actor vs input "i" with actor "a"
	if invokeHashes(m("i\x00a", ""))[0] == invokeHashes(m("i", "a"))[0] {
		t.Fatal("input/actor boundary is ambiguous")
	}
}
