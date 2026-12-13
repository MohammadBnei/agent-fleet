//go:build integration

package dashboard

import (
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/auth"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// docs/adr/0091 step 6b-2: a characters row is a standing session on a role spec, and its name may not be a role's or a
// definition's, at create and at start.
func TestCharacterRowStartAndWarm(t *testing.T) {
	s, prov, _, store, pool := newDefinitionsServerPool(t)
	ctx := auth.WithIdentity(context.Background(), auth.Identity{Sub: "root", Groups: []string{auth.RequiredGroup}})
	s.caps.MaxStanding = 2
	s.gatewayModels = true // the dev preset runs on a gateway model

	// Names: a role's, a current definition's (the repo's opus-workspace.yaml) and a malformed one.
	for name, want := range map[string]connect.Code{"dev": connect.CodeInvalidArgument, "foreman": connect.CodeInvalidArgument,
		"BAD_name": connect.CodeInvalidArgument, "opus-workspace": connect.CodeFailedPrecondition} {
		if err := s.CheckCharacterName(name); code(err) != want {
			t.Errorf("CheckCharacterName(%q) = %v, want %v", name, err, want)
		}
	}
	if err := s.CheckCharacterName("ada"); err != nil {
		t.Errorf("a free name: %v", err)
	}
	// A definition that appeared after the row was made: Start refuses it.
	late := sessions.CharacterRow{Name: "opus-workspace", Role: "ops", Repo: "dream-analyst", Persona: []byte("{}"), CreatedBy: "root"}
	if err := store.CreateCharacterRow(ctx, late); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartStanding(ctx, connect.NewRequest(&agentfleetv1.StartStandingRequest{Definition: "opus-workspace"})); code(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(errText(err), "definition") {
		t.Fatalf("Start of a row named like a definition: %v", err)
	}

	row := sessions.CharacterRow{Name: "ada", Role: "dev", Repo: "dream-analyst", Prompt: "You keep the notes.", Persona: []byte("{}"), CreatedBy: "root"}
	if err := store.CreateCharacterRow(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateCharacterRow(ctx, row); !errors.Is(err, sessions.ErrCharacterExists) {
		t.Fatalf("a second create: %v", err)
	}
	res, err := s.StartStanding(ctx, connect.NewRequest(&agentfleetv1.StartStandingRequest{Definition: "ada"}))
	if err != nil {
		t.Fatal(err)
	}
	id := res.Msg.GetSession().GetId()
	got, err := store.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Character == nil || *got.Character != "ada" || got.DefinitionName != nil || got.Role == nil || *got.Role != "dev" ||
		got.TrustSet != "BC" || *got.Invoker != "standing:ada" || *got.Lifecycle != "standing" || got.AgentSpecSHA == nil {
		t.Fatalf("the row's session: %+v", got)
	}
	if again, err := store.StandingByName(ctx, "ada"); err != nil || again.ID != id {
		t.Fatalf("StandingByName: %v %v", again, err)
	}
	_, spec, sha, err := store.RoleSpec(ctx, id)
	if err != nil || !strings.Contains(string(spec), "You keep the notes.") || sha != *got.AgentSpecSHA {
		t.Fatalf("the pinned spec carries the prompt: %s %v", spec, err)
	}

	// The warm sends the character and the pod is kept.
	if _, err := s.WarmSession(ctx, connect.NewRequest(&agentfleetv1.WarmSessionRequest{SessionId: id})); err != nil {
		t.Fatal(err)
	}
	prov.mu.Lock()
	req := prov.creates[len(prov.creates)-1]
	prov.mu.Unlock()
	if req.GetCharacter() != "ada" || req.GetRole() != "dev" || len(req.GetToolKeys()) != 0 || req.GetDefinition() != nil {
		t.Fatalf("the create: character %q role %q keys %v definition %v", req.GetCharacter(), req.GetRole(), req.GetToolKeys(), req.GetDefinition())
	}

	// An older provisioner drops the character: the pod is torn down and the warm refused.
	if _, err := pool.Exec(ctx, `UPDATE sessions SET pod_phase = NULL, lease_id = NULL WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	prov.set(func(p *definitionsProvisioner) { p.dropsCharacter = true })
	if _, err := s.WarmSession(ctx, connect.NewRequest(&agentfleetv1.WarmSessionRequest{SessionId: id})); code(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(errText(err), "character") {
		t.Fatalf("a warm on a provisioner that did not apply the character: %v", err)
	}
	prov.mu.Lock()
	torn := prov.teardowns
	prov.mu.Unlock()
	if len(torn) != 1 || torn[0] != id {
		t.Fatalf("teardowns = %v, want the character's pod", torn)
	}

	// Stop, change the row, Start: the same session takes the new spec.
	if _, err := s.StopStanding(ctx, connect.NewRequest(&agentfleetv1.StopStandingRequest{Definition: "ada"})); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET pod_phase = NULL WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	row.Prompt = "You keep the notes, and the diary."
	if err := store.UpdateCharacterRow(ctx, row); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartStanding(ctx, connect.NewRequest(&agentfleetv1.StartStandingRequest{Definition: "ada"})); err != nil {
		t.Fatal(err)
	}
	_, spec2, sha2, err := store.RoleSpec(ctx, id)
	if err != nil || !strings.Contains(string(spec2), "the diary") || sha2 == sha {
		t.Fatalf("restart did not take the updated row: %s %v", spec2, err)
	}

	// A role change shows at the next Start: the row's session takes the new role and its spec (the reviewer holds submit_review).
	if _, err := s.StopStanding(ctx, connect.NewRequest(&agentfleetv1.StopStandingRequest{Definition: "ada"})); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET pod_phase = NULL WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	row.Role = "reviewer"
	if err := store.UpdateCharacterRow(ctx, row); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartStanding(ctx, connect.NewRequest(&agentfleetv1.StartStandingRequest{Definition: "ada"})); err != nil {
		t.Fatal(err)
	}
	role, spec3, _, err := store.RoleSpec(ctx, id)
	if err != nil || role != "reviewer" || !strings.Contains(string(spec3), "submit_review") {
		t.Fatalf("restart after a role change: role %q spec %s %v", role, spec3, err)
	}
	prov.set(func(p *definitionsProvisioner) { p.dropsCharacter = false })
	if _, err := s.WarmSession(ctx, connect.NewRequest(&agentfleetv1.WarmSessionRequest{SessionId: id})); err != nil {
		t.Fatal(err)
	}
	prov.mu.Lock()
	last := prov.creates[len(prov.creates)-1]
	prov.mu.Unlock()
	if last.GetRole() != "reviewer" {
		t.Fatalf("the warm sent role %q, want reviewer", last.GetRole())
	}
}

// A definition's standing session of the same name is never resumed as a row: Start refuses until it is archived.
func TestCharacterRowRefusesADefinitionSession(t *testing.T) {
	s, _, _, store, pool := newDefinitionsServerPool(t)
	ctx := auth.WithIdentity(context.Background(), auth.Identity{Sub: "root", Groups: []string{auth.RequiredGroup}})
	s.gatewayModels = true
	if _, err := pool.Exec(ctx, `INSERT INTO agent_definitions (name, sha, spec, effective, valid) VALUES ('ghost', 'sha-one', '{}', '{}', true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO sessions (repo, definition_name, definition_sha, owner, invoker, thread_key, lifecycle, started_by, stopped_at)
		VALUES ('dream-analyst', 'ghost', 'sha-one', 'client:standing:ghost', 'standing:ghost', 'main', 'standing', 'root', now())`); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateCharacterRow(ctx, sessions.CharacterRow{Name: "ghost", Role: "dev", Repo: "dream-analyst", Persona: []byte("{}"), CreatedBy: "root"}); err != nil {
		t.Fatal(err)
	}
	_, err := s.StartStanding(ctx, connect.NewRequest(&agentfleetv1.StartStandingRequest{Definition: "ghost"}))
	if code(err) != connect.CodeFailedPrecondition || !strings.Contains(errText(err), "definition's standing session") {
		t.Fatalf("Start of a row over a stopped definition session: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sessions WHERE character = 'ghost'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a row session was made: %d %v", n, err)
	}
}
