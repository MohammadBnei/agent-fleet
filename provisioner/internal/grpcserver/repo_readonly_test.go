package grpcserver

import "testing"

// docs/adr/0091 §2 and §4: the trust wall, plus the owner's infra-write switch OFF, which makes infra-bootstrap PR-only.
func TestRepoReadOnly(t *testing.T) {
	for _, c := range []struct {
		role, set, repo string
		infraRO, want   bool
	}{
		{"", "BC", "agent-fleet", false, false},
		{"", "AC", "infra-bootstrap", false, false}, // switch ON: write on infra, as before
		{"", "AC", "infra-bootstrap", true, true},   // switch OFF: read vault
		{"", "AC", "agent-fleet", true, false},      // OFF touches only infra-bootstrap
		{"", "AB", "agent-fleet", false, true},      // no C: read
		{"", "", "agent-fleet", false, true},        // fails closed
		{"reviewer", "BC", "agent-fleet", false, true},
		{"", "AB", "infra-bootstrap", false, true},
	} {
		if got := repoReadOnly(c.role, c.set, c.repo, c.infraRO); got != c.want {
			t.Errorf("repoReadOnly(%q, %q, %q, %v) = %v, want %v", c.role, c.set, c.repo, c.infraRO, got, c.want)
		}
	}
}
