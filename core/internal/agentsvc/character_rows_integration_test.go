//go:build integration

package agentsvc

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/auth"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// docs/adr/0091 step 6b-2: the owner makes and edits a row; a role's name, a bad repo and a second create are refused;
// the row is listed with no turn budget; its spawns are roles under code-constant caps.
func TestCharacterRows_APIAndSpawns(t *testing.T) {
	ctx := context.Background()
	s, store, _, _ := newRoleServer(t)
	admin := auth.Identity{Sub: "root", Groups: []string{auth.RequiredGroup}}
	owner := withPrincipal(auth.WithIdentity(ctx, admin), Principal{Member: &admin})
	member := auth.Identity{Sub: "m", Groups: []string{"shared-notes"}}
	guest := withPrincipal(auth.WithIdentity(ctx, member), Principal{Member: &member})
	create := func(c context.Context, name, role, repo string) (*connect.Response[agentfleetv1.CreateCharacterResponse], error) {
		return s.CreateCharacter(c, connect.NewRequest(&agentfleetv1.CreateCharacterRequest{Name: name, Role: role, Repo: repo, Prompt: "Watch the cluster.",
			Persona: &agentfleetv1.CharacterPersona{DisplayName: "Ops Lead", Home: "world"}}))
	}
	if _, err := create(guest, "ops-lead", "ops", "wird"); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("a member creates: %v", err)
	}
	for _, tc := range []struct {
		name, role, repo string
		want             connect.Code
	}{
		{"reviewer", "ops", "wird", connect.CodeInvalidArgument}, // a role's name
		{"ops-lead", "nope", "wird", connect.CodeInvalidArgument},
		{"ops-lead", "ops", "nowhere", connect.CodeInvalidArgument},
		{"ops-lead", "ops", "dormant", connect.CodeFailedPrecondition},
	} {
		if _, err := create(owner, tc.name, tc.role, tc.repo); connect.CodeOf(err) != tc.want {
			t.Errorf("create %+v: %v, want %v", tc, err, tc.want)
		}
	}
	res, err := create(owner, "ops-lead", "ops", "wird")
	if err != nil {
		t.Fatal(err)
	}
	if c := res.Msg.GetCharacter(); c.GetName() != "ops-lead" || c.GetState() != "stopped" || c.GetDisplayName() != "Ops Lead" ||
		c.GetBudget().GetLimit() != 0 || c.GetBudget().GetHeld() || c.GetSpawns().GetLimit() != 1 {
		t.Fatalf("the created character: %v", c)
	}
	if _, err := create(owner, "ops-lead", "ops", "wird"); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("a second create: %v", err)
	}
	if _, err := s.UpdateCharacter(owner, connect.NewRequest(&agentfleetv1.UpdateCharacterRequest{Name: "nobody", Role: "ops", Repo: "wird"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("update of no row: %v", err)
	}
	if _, err := s.UpdateCharacter(owner, connect.NewRequest(&agentfleetv1.UpdateCharacterRequest{Name: "ops-lead", Role: "dev", Repo: "wird", Prompt: "New."})); err != nil {
		t.Fatal(err)
	}
	if r, _ := store.CharacterRowByName(ctx, "ops-lead"); r.Role != "dev" || r.Prompt != "New." {
		t.Fatalf("the row after update: %+v", r)
	}
	list, err := s.ListCharacters(owner, connect.NewRequest(&agentfleetv1.ListCharactersRequest{}))
	if err != nil || len(list.Msg.GetCharacters()) != 1 || list.Msg.GetCharacters()[0].GetName() != "ops-lead" {
		t.Fatalf("ListCharacters: %v %v", list, err)
	}

	// A started row spawns roles: caps are constants, one at a time.
	id, err := store.Create(ctx, sessions.CreateParams{Repo: "wird", Owner: "client:standing:ops-lead", Visibility: "private", Lifecycle: sessions.Standing,
		Invoker: "standing:ops-lead", ThreadKey: "main", StartedBy: "root", TrustSet: "BC", Role: "dev", AgentSpec: []byte("{}"), AgentSpecSHA: "x", Character: "ops-lead"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := store.StandingByName(ctx, "ops-lead"); err != nil || got.ID != id {
		t.Fatalf("StandingByName: %v %v", got, err)
	}
	if _, err := s.SpawnWorker(ctx, id, "d", "", "", "", "x", "k0"); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("a row spawning a definition: %v", err)
	}
	if _, err := s.SpawnWorker(ctx, id, "", "foreman", "wird", "", "x", "k1"); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("foreman: %v", err)
	}
	run, err := s.SpawnWorker(ctx, id, "", "dev", "ukubi-game", "", "one", "k2")
	if err != nil {
		t.Fatalf("first spawn: %v", err)
	}
	if _, err := s.SpawnWorker(ctx, id, "", "dev", "ukubi-game", "", "two", "k3"); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Errorf("a second at once: %v", err)
	}
	if err := store.Archive(ctx, run); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SpawnWorker(ctx, id, "", "dev", "ukubi-game", "", "two", "k3"); err != nil {
		t.Errorf("after the first ended: %v", err)
	}
}
