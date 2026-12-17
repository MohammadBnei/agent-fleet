package agentsvc

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/MohammadBnei/agent-fleet/core/internal/roles"
)

// AllowList is a list of allowed values.
type AllowList struct {
	Allow []string
}

// ClientSpec is what a registered client may do.
type ClientSpec struct {
	// TokenRef names core's env var holding the client's bearer for :9091.
	// Empty is an in-process client (the bridge's dispatcher, docs/adr/0066
	// §3): it never matches a bearer, so its rights are not reachable from the
	// network.
	TokenRef string
	Actors   AllowList
	// AnnounceSessions: core publishes dev.bnei.fleet.session.waiting and
	// .resumed to the bridge for the sessions this client opened, under
	// fleet/client/<name>/ (docs/adr/0078, core/internal/announce). Never for
	// anyone else's sessions.
	AnnounceSessions bool
	// MaxParked caps this client's parked single-shot runs: Invoke refuses a
	// new run with PARKED_LIMIT while that many wait on a decision
	// (docs/adr/0070 §1). Unset is DefaultMaxParked.
	MaxParked *int
	// Answers "none" stops this client from answering the gates on the runs it
	// owns (the calls in answerCalls), so they reach the owner
	// (docs/adr/0089 §2). Empty keeps the default: a client answers its own runs.
	Answers string
}

// AnswersNone is ClientSpec.Answers' only non-default value.
const AnswersNone = "none"

// DefaultMaxParked is a client's maxParked when the table sets none.
const DefaultMaxParked = 20

// ParkedCap is s.MaxParked, or DefaultMaxParked when unset.
func (s ClientSpec) ParkedCap() int {
	if s.MaxParked == nil {
		return DefaultMaxParked
	}
	return *s.MaxParked
}

// Client is one row of the registered table.
type Client struct {
	Name string
	Spec ClientSpec
}

// registered is the fleet's client table (docs/adr/0066 §3, docs/adr/0091 step 12): who may call AgentService, by
// which token, as which actors. It is code so that a client's rights are reviewed with core. TokenRef names core's env
// var holding the bearer (a KEY, never a value); an unset or short token disables the client.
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
	}},
	// The owner's Mac Claude Code session driving workers directly.
	{Name: "mac", Spec: ClientSpec{
		TokenRef: "FLEET_CLIENT_TOKEN_MAC", Answers: AnswersNone,
		Actors: AllowList{Allow: []string{"MohammadBnei"}}, MaxParked: ptr(3),
	}},
	// ukubi-game: its character threads and role sessions.
	{Name: "ukubi-game", Spec: ClientSpec{
		TokenRef: "FLEET_CLIENT_TOKEN_UKUBI_GAME",
		Actors:   AllowList{Allow: []string{"MohammadBnei"}},
	}},
	// The game on the local kind stack (docs/adr/0080 §3); its token is set only there, so it is disabled elsewhere.
	{Name: "game", Spec: ClientSpec{
		TokenRef: "FLEET_CLIENT_TOKEN_GAME", AnnounceSessions: true,
		Actors: AllowList{Allow: []string{"MohammadBnei"}},
	}},
}

func ptr(n int) *int { return &n }

// Registered is every client, by name. Callers get a copy.
func Registered() []Client { return slices.Clone(registered) }

var (
	clientNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	envKeyRe     = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	loginRe      = regexp.MustCompile(`^[A-Za-z0-9-]{1,39}$`)
	repoNameRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
)

// roleActor: n is <role>@<repo> for a role a mention wakes.
func roleActor(n string) bool {
	role, repo, ok := strings.Cut(n, "@")
	return ok && slices.Contains(roles.Addressable, role) && repoNameRe.MatchString(repo)
}

// checkClient is the sanity rules for one table row, run by a test.
func checkClient(c Client) error {
	s := c.Spec
	var errs []error
	if !clientNameRe.MatchString(c.Name) || strings.HasPrefix(c.Name, "standing:") {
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
		if n, ok := strings.CutPrefix(a, "agent:"); ok && roleActor(n) {
			continue
		}
		if !loginRe.MatchString(a) {
			errs = append(errs, fmt.Errorf("actors.allow: %q is not a forge login or agent:<role>@<repo>", a))
		}
	}
	return errors.Join(errs...)
}
