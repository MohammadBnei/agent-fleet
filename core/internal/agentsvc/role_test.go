package agentsvc

import (
	"testing"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// docs/adr/0091 step 5d: a role request's hash starts "@role" (no definition name can), and a definition's hash is
// byte-identical to what a claim stored before this change holds.
func TestRoleRequestHash(t *testing.T) {
	def := &agentfleetv1.InvokeRequest{Definition: "d", Input: "go", Actor: "a"}
	if got, want := invokeHashes(def)[0], requestSHA("invoke", "d", "go", "a"); got != want {
		t.Fatalf("a definition's invoke hash moved: %s, want %s", got, want)
	}
	if n := len(invokeHashes(def)); n != 1 {
		t.Fatalf("an actor was named, so the legacy shape must not be accepted: %d hashes", n)
	}
	if got, want := invokeHashes(&agentfleetv1.InvokeRequest{Definition: "d", Input: "go"})[1], requestSHA("invoke", "d", "go"); got != want {
		t.Fatalf("the legacy three-part hash is gone: %s, want %s", got, want)
	}
	role := &agentfleetv1.InvokeRequest{Role: "dev", Repo: "ukubi-game", Input: "go", Actor: "a"}
	rh := invokeHashes(role)
	if len(rh) != 1 || rh[0] == invokeHashes(def)[0] {
		t.Fatalf("a role's hash is its own shape: %v", rh)
	}
	// Role, repo and model each change it.
	for _, m := range []*agentfleetv1.InvokeRequest{
		{Role: "reviewer", Repo: "ukubi-game", Input: "go", Actor: "a"},
		{Role: "dev", Repo: "wird", Input: "go", Actor: "a"},
		{Role: "dev", Repo: "ukubi-game", Model: "kimi-k2-7-code", Input: "go", Actor: "a"},
	} {
		if invokeHashes(m)[0] == rh[0] {
			t.Errorf("%+v hashes like the base request", m)
		}
	}
}
