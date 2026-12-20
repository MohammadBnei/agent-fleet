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
	// docs/adr/0092 §5: what a run is for joins the hash in two slots, in order, so neither field reads as the other.
	withIssue := m("i", "x")
	withIssue.Issue = 5
	withRef := m("i", "x")
	withRef.Ref = "5"
	if invokeHashes(withIssue)[0] == invokeHashes(m("i", "x"))[0] || invokeHashes(withRef)[0] == invokeHashes(m("i", "x"))[0] {
		t.Fatal("an issue or a ref does not move the hash")
	}
	if invokeHashes(withIssue)[0] == invokeHashes(withRef)[0] {
		t.Fatal(`issue 5 and ref "5" hash the same`)
	}
	// A request that names neither keeps the hash claims were stored with before this change.
	if got := invokeHashes(m("i", "x"))[0]; got != legacyInvokeSHA {
		t.Fatalf("hash without issue or ref = %s, want the stored shape %s", got, legacyInvokeSHA)
	}
}

// legacyInvokeSHA is invokeHashes(m("i", "x")) before issue and ref joined it: a claim stored by an older core.
const legacyInvokeSHA = "4405f7b06c4adac0a2f7ad8f3afdfc302ad642772da101ddf57d1df0b4aa7f07"
