package grpcserver

import (
	"testing"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// docs/adr/0091 §2 and §4: core's grant, plus the owner's infra-write switch OFF, which makes infra-bootstrap PR-only.
func TestRepoReadOnly(t *testing.T) {
	forge := &agentfleetv1.WriteGrant{Forge: true, Cluster: true}
	for _, c := range []struct {
		write         *agentfleetv1.WriteGrant
		repo          string
		infraRO, want bool
	}{
		{forge, "agent-fleet", false, false},
		{forge, "infra-bootstrap", false, false}, // switch ON: write on infra, as before
		{forge, "infra-bootstrap", true, true},   // switch OFF: read vault
		{forge, "agent-fleet", true, false},      // OFF touches only infra-bootstrap
		{&agentfleetv1.WriteGrant{Cluster: true}, "agent-fleet", false, true},
		{&agentfleetv1.WriteGrant{}, "infra-bootstrap", false, true},
		{nil, "agent-fleet", false, true}, // an older core
	} {
		if got := repoReadOnly(c.write, c.repo, c.infraRO); got != c.want {
			t.Errorf("repoReadOnly(%v, %q, %v) = %v, want %v", c.write, c.repo, c.infraRO, got, c.want)
		}
	}
}
