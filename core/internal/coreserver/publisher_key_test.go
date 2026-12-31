package coreserver

import (
	"testing"

	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
)

// A characters row publishes under its own name, a definition under its name, a role session as role@repo
// (docs/adr/0091 §4, step 6b-2).
func TestPublisherKey(t *testing.T) {
	s := func(v string) *string { return &v }
	for _, tc := range []struct {
		name string
		t    sessions.Session
		want string
	}{
		{"definition", sessions.Session{DefinitionName: s("ops-lead")}, "ops-lead"},
		{"character row", sessions.Session{Role: s("ops"), Repo: "wird", Character: s("ada")}, "ada"},
		{"role", sessions.Session{Role: s("dev"), Repo: "wird"}, "dev@wird"},
		{"no preset", sessions.Session{Repo: "wird"}, "console@wird"},
	} {
		if got := publisherKey(&tc.t); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
