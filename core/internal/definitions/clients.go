package definitions

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// registered is the fleet's client table (docs/adr/0066 §3, docs/adr/0091 step 12): who may call AgentService, by
// which token, as which actors. It was definitions/clients/*.yaml; it is code now so that a client's rights are
// reviewed with core and survive a missing or stale definitions sync. TokenRef names core's env var holding the
// bearer (a KEY, never a value); an unset or short token disables the client.
var registered = []Client{
	// The event bridge's dispatcher runs inside core (no tokenRef, so no bearer on :9091 ever matches it).
	// Forgejo logins, and agent:<role>@<repo> for a role session whose PublishEvent hand-offs may wake.
	{Name: "bridge", Spec: ClientSpec{
		Actors: AllowList{Allow: []string{"MohammadBnei", "agent:reviewer@agent-fleet"}},
	}},
	// The village foremen (docs/adr/0089). Gate answers reach the owner, not the foreman that started a worker.
	{Name: "foreman", Spec: ClientSpec{
		TokenRef: "FLEET_CLIENT_TOKEN_FOREMAN", Answers: AnswersNone,
		Actors: AllowList{Allow: []string{"MohammadBnei"}}, MaxParked: ptr(5),
		Definitions: []string{"worker-ukubi-game"},
	}},
	// The owner's Mac Claude Code session driving workers directly.
	{Name: "mac", Spec: ClientSpec{
		TokenRef: "FLEET_CLIENT_TOKEN_MAC", Answers: AnswersNone,
		Actors: AllowList{Allow: []string{"MohammadBnei"}}, MaxParked: ptr(3),
		Definitions: []string{"worker-ukubi-game", "worker-ukubi-ui"},
	}},
	// ukubi-game: its residents. The list empties, and goes with the game-* definitions, once ukubi-game stops
	// calling ListDefinitions (ADR-0091 step 8).
	{Name: "ukubi-game", Spec: ClientSpec{
		TokenRef: "FLEET_CLIENT_TOKEN_UKUBI_GAME",
		Actors:   AllowList{Allow: []string{"MohammadBnei"}},
		Definitions: []string{
			"game-agent-fleet",
			"game-dream-analyst",
			"game-drop",
			"game-editable-blog",
			"game-has-journal",
			"game-hq",
			"game-infra-bootstrap",
			"game-mountain",
			"game-pi-lab",
			"game-ukubi-bridge",
			"game-ukubi-game",
			"game-ukubi-go",
			"game-ukubi-kit",
			"game-ukubi-meet",
			"game-ukubi-stt",
			"game-vos-monolith",
			"game-wird",
		},
	}},
	// The game on the local kind stack (docs/adr/0080 §3); its token is set only there, so it is disabled elsewhere.
	{Name: "game", Spec: ClientSpec{
		TokenRef: "FLEET_CLIENT_TOKEN_GAME", AnnounceSessions: true,
		Actors:      AllowList{Allow: []string{"MohammadBnei"}},
		Definitions: []string{"game-ukubi-game"},
	}},
}

func ptr(n int) *int { return &n }

// Registered is every client, by name. Callers get a copy.
func Registered() []Client { return slices.Clone(registered) }

// checkClient is the sanity rules for one table row, run by a test.
func checkClient(c Client) error {
	s := c.Spec
	var errs []error
	if !nameRe.MatchString(c.Name) || strings.HasPrefix(c.Name, standingPrincipal) {
		errs = append(errs, fmt.Errorf("name %q is not a client name", c.Name))
	}
	if s.TokenRef != "" && (!envKeyRe.MatchString(s.TokenRef) || !strings.HasPrefix(s.TokenRef, "FLEET_CLIENT_TOKEN_")) {
		errs = append(errs, fmt.Errorf("tokenRef must be a secret KEY name FLEET_CLIENT_TOKEN_* matching %s", envKeyRe))
	}
	if s.Answers != "" && s.Answers != AnswersNone {
		errs = append(errs, fmt.Errorf("answers must be %q or unset, got %q", AnswersNone, s.Answers))
	}
	if s.MaxParked != nil && *s.MaxParked < 1 {
		errs = append(errs, fmt.Errorf("maxParked must be a positive integer, got %d", *s.MaxParked))
	}
	if len(s.Actors.Allow) == 0 {
		errs = append(errs, errors.New("actors.allow must not be empty"))
	}
	for _, a := range s.Actors.Allow {
		if n, ok := strings.CutPrefix(a, "agent:"); ok && (nameRe.MatchString(n) || roleActor(n)) {
			continue
		}
		if !loginRe.MatchString(a) {
			errs = append(errs, fmt.Errorf("actors.allow: %q is not a forge login, agent:<definition> or agent:<role>@<repo>", a))
		}
	}
	return errors.Join(errs...)
}
