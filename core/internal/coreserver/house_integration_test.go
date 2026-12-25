//go:build integration

package coreserver

import (
	"context"
	"strings"
	"testing"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"

	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
	"github.com/MohammadBnei/agent-fleet/core/internal/repos"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
)

// The page is read at GetSession: a session that does no coding job gets the repos with the forge's lines and its own
// body; any other session gets none.
func TestGetSession_HouseForAPlainRoleOnly(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := sessions.NewStore(pool)
	rs := repos.NewStore(pool)
	if _, err := rs.Sync(ctx, []repos.GitHubRepo{{ID: 9, FullName: "MohammadBnei/wird", Name: "wird", CloneURL: "https://git.bnei.dev/MohammadBnei/wird.git", DefaultBranch: "main", Description: "Prayer and Quran app"}}, nil); err != nil {
		t.Fatal(err)
	}
	mk := func(role, character string) string {
		t.Helper()
		id, err := store.Create(ctx, sessions.CreateParams{TrustSet: "AB", Repo: "wird", PermissionMode: "default", Role: role, Character: character,
			AgentSpec: []byte(`{"sidecarTools":["send_message"],"lifecycle":"standing"}`), AgentSpecSHA: "sha-" + role,
			Owner: "client:standing:" + character, Visibility: "private", Lifecycle: sessions.Standing, Invoker: "standing:" + character, ThreadKey: "main", StartedBy: "moha"})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	voice, dev := mk("voice", "land-voice"), mk("dev", "builder")
	s := &Server{sessions: store, repos: rs}
	got, err := s.GetSession(ctx, &agentfleetv1.GetSessionRequest{Id: voice})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"- wird: Prayer and Quran app", "- character: land-voice", "- session: " + voice} {
		if !strings.Contains(got.GetHouse(), want) {
			t.Errorf("the voice's page lacks %q:\n%s", want, got.GetHouse())
		}
	}
	if strings.Contains(got.GetHouse(), "moha") || strings.Contains(strings.ToLower(got.GetHouse()), "owner:") {
		t.Errorf("the page names a person:\n%s", got.GetHouse())
	}
	other, err := s.GetSession(ctx, &agentfleetv1.GetSessionRequest{Id: dev})
	if err != nil {
		t.Fatal(err)
	}
	if other.GetHouse() != "" {
		t.Errorf("a coding role got the page: %q", other.GetHouse())
	}
}
