//go:build integration

package agentsvc

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/auth"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// docs/adr/0091 step 6b-2: the owner makes and edits a row; a role's name, a bad repo and a second create are refused;
// the row is listed with no turn budget; its spawns are roles with no caps.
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
		c.GetRow().GetRole() != "ops" || c.GetRow().GetRepo() != "wird" || c.GetBudget().GetLimit() != 0 || c.GetBudget().GetHeld() || c.GetSpawns().GetLimit() != 0 {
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

	// A started row spawns roles, with no caps of its own.
	id, err := store.Create(ctx, sessions.CreateParams{Repo: "wird", Owner: "client:standing:ops-lead", Visibility: "private", Lifecycle: sessions.Standing,
		Invoker: "standing:ops-lead", ThreadKey: "main", StartedBy: "root", TrustSet: "BC", Role: "dev", AgentSpec: []byte("{}"), AgentSpecSHA: "x", Character: "ops-lead"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := store.StandingByName(ctx, "ops-lead"); err != nil || got.ID != id {
		t.Fatalf("StandingByName: %v %v", got, err)
	}
	if _, err := s.SpawnWorker(ctx, id, "d", "", "", "", "x", "k0"); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("a row spawning a definition: %v", err)
	}
	if _, err := s.SpawnWorker(ctx, id, "", "foreman", "wird", "", "x", "k1"); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("foreman: %v", err)
	}
	// No caps (owner ruling 5): several runs at once, and more than ops-lead's old six an hour.
	for i := 0; i < 8; i++ {
		if _, err := s.SpawnWorker(ctx, id, "", "dev", "ukubi-game", "", "go", fmt.Sprintf("k%d", i+10)); err != nil {
			t.Fatalf("spawn %d: %v", i, err)
		}
	}
}

// ArchiveCharacter archives a stopped definition's standing session and refuses a started one.
func TestCharacterRows_ArchiveDefinitionSession(t *testing.T) {
	ctx := context.Background()
	s, store, _, pool := newRoleServer(t)
	admin := auth.Identity{Sub: "root", Groups: []string{auth.RequiredGroup}}
	owner := withPrincipal(auth.WithIdentity(ctx, admin), Principal{Member: &admin})
	member := auth.Identity{Sub: "m", Groups: []string{"shared-notes"}}
	guest := withPrincipal(auth.WithIdentity(ctx, member), Principal{Member: &member})
	archive := func(c context.Context, name string) error {
		_, err := s.ArchiveCharacter(c, connect.NewRequest(&agentfleetv1.ArchiveCharacterRequest{Name: name}))
		return err
	}
	// A session a retired definition left behind: ArchiveCharacter exists to free its name.
	if _, err := pool.Exec(ctx, `INSERT INTO agent_definitions (name, sha, spec, effective, valid) VALUES ('d', 'sha1', '{}', '{}', true)`); err != nil {
		t.Fatal(err)
	}
	id, err := store.Create(ctx, sessions.CreateParams{Repo: "wird", Owner: "client:standing:d", Visibility: "private", Lifecycle: sessions.Standing,
		Invoker: "standing:d", ThreadKey: "main", StartedBy: "root", TrustSet: "BC", Role: "dev", AgentSpec: []byte("{}"), AgentSpecSHA: "x", DefinitionName: "d", DefinitionSHA: "sha1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := archive(guest, "d"); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("a member archives: %v", err)
	}
	if err := archive(owner, "nobody"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("archive of no session: %v", err)
	}
	if err := archive(owner, "d"); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("archive of a started one: %v", err)
	}
	if _, err := s.dash.StopStanding(ctx, connect.NewRequest(&agentfleetv1.StopStandingRequest{Definition: "d"})); err != nil {
		t.Fatal(err)
	}
	// A Start that lands after the caller looked un-stops the row: the write itself refuses the archive.
	if _, err := pool.Exec(ctx, `UPDATE sessions SET stopped_at = NULL WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := s.dash.ArchiveStoppedSession(ctx, id); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("archive after a restart: %v", err)
	}
	if sess, err := store.Get(ctx, id); err != nil || sess.ArchivedAt != nil {
		t.Fatalf("a started session was archived: %+v %v", sess, err)
	}
	if _, err := s.dash.StopStanding(ctx, connect.NewRequest(&agentfleetv1.StopStandingRequest{Definition: "d"})); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateCharacterRow(ctx, sessions.CharacterRow{Name: "rowy", Role: "dev", Repo: "wird", Persona: []byte("{}"), CreatedBy: "root"}); err != nil {
		t.Fatal(err)
	}
	if err := archive(owner, "rowy"); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("archive of a row's name: %v", err)
	}
	if err := archive(owner, "d"); err != nil {
		t.Fatal(err)
	}
	if sess, err := store.Get(ctx, id); err != nil || sess.ArchivedAt == nil {
		t.Fatalf("the session after archive: %+v %v", sess, err)
	}
}

// DeleteCharacter stops and archives the row's session and deletes the row, which frees the name.
func TestCharacterRows_Delete(t *testing.T) {
	ctx := context.Background()
	s, store, _, _ := newRoleServer(t)
	admin := auth.Identity{Sub: "root", Groups: []string{auth.RequiredGroup}}
	owner := withPrincipal(auth.WithIdentity(ctx, admin), Principal{Member: &admin})
	member := auth.Identity{Sub: "m", Groups: []string{"shared-notes"}}
	guest := withPrincipal(auth.WithIdentity(ctx, member), Principal{Member: &member})
	del := func(c context.Context, name string) error {
		_, err := s.DeleteCharacter(c, connect.NewRequest(&agentfleetv1.DeleteCharacterRequest{Name: name}))
		return err
	}
	if err := store.CreateCharacterRow(ctx, sessions.CharacterRow{Name: "ada", Role: "dev", Repo: "wird", Persona: []byte("{}"), CreatedBy: "root"}); err != nil {
		t.Fatal(err)
	}
	id, err := store.Create(ctx, sessions.CreateParams{Repo: "wird", Owner: "client:standing:ada", Visibility: "private", Lifecycle: sessions.Standing,
		Invoker: "standing:ada", ThreadKey: "main", StartedBy: "root", TrustSet: "BC", Role: "dev", AgentSpec: []byte("{}"), AgentSpecSHA: "x", Character: "ada"})
	if err != nil {
		t.Fatal(err)
	}
	if err := del(guest, "ada"); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("a member deletes: %v", err)
	}
	if err := del(owner, "nobody"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("delete of no row: %v", err)
	}
	if err := del(owner, "ada"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CharacterRowByName(ctx, "ada"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("the row is still there: %v", err)
	}
	if sess, err := store.Get(ctx, id); err != nil || sess.ArchivedAt == nil || sess.StoppedAt == nil {
		t.Fatalf("the session after delete: %+v %v", sess, err)
	}
	if _, err := store.StandingByCharacter(ctx, "ada"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("a live standing session remains: %v", err)
	}
	if err := del(owner, "ada"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("a second delete: %v", err)
	}
}
