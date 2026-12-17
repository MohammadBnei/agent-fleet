package agentsvc

import (
	"testing"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// docs/adr/0091 step 5d: role, repo and model each change a role request's hash.
func TestRoleRequestHash(t *testing.T) {
	role := &agentfleetv1.InvokeRequest{Role: "dev", Repo: "ukubi-game", Input: "go", Actor: "a"}
	rh := invokeHashes(role)
	if len(rh) != 1 {
		t.Fatalf("a role's hash is one shape: %v", rh)
	}
	for _, m := range []*agentfleetv1.InvokeRequest{
		{Role: "reviewer", Repo: "ukubi-game", Input: "go", Actor: "a"},
		{Role: "dev", Repo: "ukubi-game", Model: "kimi-k2-7-code", Input: "go", Actor: "a"},
		{Role: "dev", Repo: "wird", Input: "go", Actor: "a"},
	} {
		if invokeHashes(m)[0] == rh[0] {
			t.Errorf("%+v hashes like the base request", m)
		}
	}
}
