package definitions

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"

	"github.com/MohammadBnei/agent-fleet/core/internal/events"
)

// KnownGroups is the audience groups a definition may name, and so the groups
// that may log in to the console (docs/adr/0066 §2).
func KnownGroups() []string { return slices.Clone(knownGroups) }

// The fleet ceiling (docs/adr/0062 §1). A definition can only narrow within
// these; every rule is judged on the EFFECTIVE spec, so a child cannot widen
// what its parent was allowed.
var (
	knownGroups = []string{"platform-admins", "shared-notes"}
	// ModelCeiling must stay a subset of the console's validModels
	// (dashboard/ceiling_test.go), or a definition could name a model the
	// console would refuse.
	// Gateway ids (internal/models) ride the llm-gateway, not the subscription.
	ModelCeiling = []string{"claude-opus-5-5", "claude-opus-5", "claude-sonnet-5", "claude-haiku-4-5",
		"zai-org-glm-5", "z-ai-glm-5-3", "kimi-k2-7-code", "qwen3-coder-480b-a35b-instruct-turbo", "deepseek-v4-1-flash"}
	// ModeCeiling: the modes that keep canUseTool in the loop. auto is the
	// fleet's auto, not the SDK's: the worker runs a definition session in
	// auto with the SDK in default, so every call that is not auto-safe still
	// reaches canUseTool (docs/adr/0076 §1). Not dontAsk (docs/adr/0067 §4):
	// it never calls canUseTool, and with allowedTools holding only sidecar
	// tools it would deny everything tools.allow lists.
	ModeCeiling = []string{"auto", "default", "plan"}
	// skipsCanUseTool is rejected BY NAME, so the error says why.
	skipsCanUseTool = []string{"acceptEdits", "bypassPermissions"}
	// SDK 0.3.301 EffortLevel.
	EffortLevels   = []string{"low", "medium", "high", "xhigh", "max"}
	toolCeiling    = []string{"Read", "Edit", "Write", "Glob", "Grep", "Bash", "TodoWrite"}
	sidecarCeiling = []string{"AskUserQuestion", "send_message", "wait_for_messages", "set_session_meta", "publish_event", "draft_card", "submit_review", "memory_write",
		"spawn_worker", "wait_for_result", "open_issue", "list_responder_cards", "view_logs", "query_metrics", "speak", "kubectl_read", "run_code",
		"forge_list", "forge_read", "forge_comment"}
	// reachTools are a standing character's alone (ADR-0084 §6).
	reachTools = []string{"spawn_worker", "wait_for_result", "open_issue", "list_responder_cards", "speak", "forge_list", "forge_read", "forge_comment"}
	// readTools are reads tagged B (ADR-0086): a standing character's, and a first responder's (A·B reads, never acts).
	readTools = []string{"view_logs", "query_metrics"}
	// serviceHosts: forge and forge-api are the forge FORGE_URL names, its git and its API (VaultSpec maps them to
	// forge.Hosts), so a file says which credential goes where and the config alone says on which host.
	serviceHosts = []string{ForgeGit, ForgeAPI, "api.anthropic.com"}
	lifecycles   = []string{"resident", "single-shot", "standing"}
)

// standingPrincipal is the prefix of a standing character's principal (docs/adr/0084 §2); sessions.StandingPrefix
// is the same string, which this package cannot import.
const standingPrincipal = "standing:"

const (
	maxSystemPrompt  = 16 << 10
	maxOutputSchema  = 64 << 10
	maxMilliCPU      = 4000 // = limitRange.max in k8s/core.yaml (repo_test.go)
	maxMemoryMi      = 4096
	maxTurns         = 500
	maxTimeout       = 12 * time.Hour
	maxStartupBudget = 15 * time.Minute
	// Below SESSION_RETENTION as deployed (6d, k8s/core.yaml), which the
	// retention sweep no longer applies to a parked run (docs/adr/0070 §6).
	maxAnswerTimeout = 5 * 24 * time.Hour
)

var (
	// Also a valid Kubernetes label value: the pod profile labels by it.
	dns1123Label = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	nameRe       = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	originRe     = regexp.MustCompile(`^https://([a-z0-9-]+(\.[a-z0-9-]+)*)(:[0-9]{1,5})?$`)
	githubPath   = regexp.MustCompile(`^/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+(\.git)?/\*$`)
	apiPath      = regexp.MustCompile(`^/repos/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/\*$`)
	// A credentials.readOnly vault takes only these narrow forms (docs/adr/0065 amendment 2026-12-08): the vault
	// matches by path prefix with no mid-path glob, so a path never ends in a bare repo glob (that would cover
	// pulls, issues, comments and the web UI, all outsider prose). One repo per path, listed explicitly.
	githubReadPath = regexp.MustCompile(`^/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+\.git/\*$`)
	apiReadPath    = regexp.MustCompile(`^/repos/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/(actions|statuses|git/refs)/\*$`)
	envKeyRe       = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	repoRe         = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	emailRe        = regexp.MustCompile(`^[^@\s]+@[^@\s]+$`)
	skillRe        = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	toolAllow      = regexp.MustCompile(`^([A-Za-z]+)(\((.+)\))?$`)
	toolDeny       = regexp.MustCompile(`^([A-Za-z_]+)(\((.+)\))?$`)
	cpuRe          = regexp.MustCompile(`^([0-9]+)(m?)$`)
	memoryRe       = regexp.MustCompile(`^([0-9]+)(Mi|Gi)$`)
	homeRe         = regexp.MustCompile(`^(world|village:[a-z0-9-]+|building:[a-z][a-z0-9-]*:[A-Za-z0-9._/-]+)$`)
	portraitRe     = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)
	loginRe        = regexp.MustCompile(`^[A-Za-z0-9-]{1,39}$`)
)

// Result is one AgentDefinition file after load.
type Result struct {
	Name      string          // metadata.name; the file stem when undecodable
	Own       json.RawMessage // the file's own spec as JSON; nil when undecodable
	Effective *Spec           // nil when Err != nil
	Abstract  bool
	Err       error
}

type parsed struct {
	path string
	raw  map[string]any // the spec node, for the top-level merge
	spec Spec           // the file's own spec
	err  error
}

// Load is pure: Registry.Sync and the CI test both call it. fileErrs holds
// every error with no definition row to live on (a bad path, an abstract
// definition's own error, a client error), so none of them is log-only.
func Load(files map[string][]byte) (results []Result, fileErrs []error) {
	results, _, fileErrs = LoadAll(files)
	return results, fileErrs
}

// LoadAll is Load plus the valid client registrations.
func LoadAll(files map[string][]byte) (results []Result, valid []Client, fileErrs []error) {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	defs := map[string]*parsed{}
	clients := map[string]string{} // name → path
	clientFiles := map[string]clientFile{}
	clientErrs := map[string]error{}
	for _, p := range paths {
		// packs/ rides along in the same listing (docs/adr/0063).
		if strings.HasSuffix(p, ".md") || strings.HasPrefix(p, "packs/") {
			continue
		}
		// A git path may be any bytes; a name column (and a proto string)
		// may not, and one bad name would fail the whole sync.
		if !utf8.ValidString(p) {
			fileErrs = append(fileErrs, fmt.Errorf("%q: not a definition path (not UTF-8)", p))
			continue
		}
		dir, base := path.Split(p)
		stem, isYAML := strings.CutSuffix(base, ".yaml")
		switch {
		case isYAML && dir == "definitions/":
			defs[stem] = parseDefinition(p, stem, files[p])
		case isYAML && dir == "definitions/clients/" && strings.HasPrefix(stem, standingPrincipal):
			// docs/adr/0084 §2: standing:<name> is a character's own principal, never a client's.
			fileErrs = append(fileErrs, fmt.Errorf("%s: the %q prefix is reserved for standing characters", p, standingPrincipal))
		case isYAML && dir == "definitions/clients/":
			var cf clientFile
			err := decodeStrict(files[p], &cf)
			if err == nil {
				err = checkHeader(cf.File, kindClient, stem)
			}
			clients[stem], clientFiles[stem], clientErrs[stem] = p, cf, err
		default:
			fileErrs = append(fileErrs, fmt.Errorf("%s: not a definition path (want definitions/<name>.yaml or definitions/clients/<name>.yaml; *.md is ignored)", p))
		}
	}

	type resolved struct {
		merged map[string]any
		eff    *Spec
		err    error
	}
	memo := map[string]resolved{}
	var resolve func(name string, chain []string) resolved
	resolve = func(name string, chain []string) resolved {
		if r, ok := memo[name]; ok {
			return r
		}
		p := defs[name]
		r := resolved{err: p.err}
		if r.err == nil {
			merged := map[string]any{}
			chain = append(slices.Clone(chain), name)
			if ext := p.spec.Extends; ext != "" {
				if i := slices.Index(chain, ext); i >= 0 {
					r.err = errors.New("extends cycle: " + strings.Join(append(chain[i:], ext), " → "))
				} else if defs[ext] == nil {
					r.err = fmt.Errorf("extends unknown definition %q", ext)
				} else if pr := resolve(ext, chain); pr.err != nil {
					r.err = fmt.Errorf("parent %q: %w", ext, pr.err)
				} else {
					// Top-level key replace: nothing below this level is merged.
					for k, v := range pr.merged {
						if k != "extends" && k != "abstract" {
							merged[k] = v
						}
					}
				}
			}
			if r.err == nil {
				for k, v := range p.raw {
					merged[k] = v
				}
				r.merged = merged
				r.eff, r.err = toSpec(merged)
				if r.err == nil {
					// docs/adr/0070 §2: every session can ask, so no definition
					// can be written without AskUserQuestion.
					if !p.spec.Abstract && !slices.Contains(r.eff.SidecarTools, "AskUserQuestion") {
						r.eff.SidecarTools = append(r.eff.SidecarTools, "AskUserQuestion")
					}
					r.err = validate(name, r.eff)
				}
			}
		}
		memo[name] = r
		return r
	}

	names := make([]string, 0, len(defs))
	for n := range defs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		p := defs[n]
		r := resolve(n, nil)
		res := Result{Name: n, Abstract: p.spec.Abstract, Effective: r.eff, Err: r.err}
		if p.err == nil {
			if b, err := json.Marshal(p.raw); err == nil {
				res.Own = b
			}
		}
		// Two-sided agreement, the definition's half: every invoker is a
		// loaded client that lists this definition back.
		if res.Err == nil {
			var errs []error
			for _, inv := range res.Effective.Invokers {
				cf, ok := clientFiles[inv]
				switch {
				case !ok || clientErrs[inv] != nil:
					errs = append(errs, fmt.Errorf("invokers: unknown client %q", inv))
				case !slices.Contains(cf.Spec.Definitions, n):
					errs = append(errs, fmt.Errorf("invokers: client %q does not list it in its definitions", inv))
				}
			}
			if len(errs) > 0 {
				res.Err = errors.Join(errs...)
			}
		}
		if res.Err != nil {
			res.Effective = nil
			if res.Abstract {
				fileErrs = append(fileErrs, fmt.Errorf("%s: %w", p.path, res.Err))
			}
		}
		results = append(results, res)
	}
	spawnTargets(results)
	islandWorkspaces(results)

	clientNames := make([]string, 0, len(clients))
	for n := range clients {
		clientNames = append(clientNames, n)
	}
	sort.Strings(clientNames)
	tokenOwner := map[string]string{}
	for _, n := range clientNames {
		// One token, one client: a shared tokenRef would authenticate as
		// whichever name sorts first.
		if ref := clientFiles[n].Spec.TokenRef; ref != "" && clientErrs[n] == nil {
			if other, dup := tokenOwner[ref]; dup {
				fileErrs = append(fileErrs, fmt.Errorf("%s: tokenRef %s is already client %q's", clients[n], ref, other))
				continue
			}
			tokenOwner[ref] = n
		}
		if err := clientErrs[n]; err != nil {
			fileErrs = append(fileErrs, fmt.Errorf("%s: %w", clients[n], err))
			continue
		}
		if err := validateClient(n, clientFiles[n].Spec, defs, results); err != nil {
			fileErrs = append(fileErrs, fmt.Errorf("%s: %w", clients[n], err))
			continue
		}
		valid = append(valid, Client{Name: n, Spec: clientFiles[n].Spec})
	}
	return results, valid, fileErrs
}

func parseDefinition(p, stem string, b []byte) *parsed {
	out := &parsed{path: p}
	// Postgres text and jsonb cannot hold U+0000, and yaml.v3 errors echo
	// keys and values verbatim. A NUL would fail the row's upsert and with it
	// the whole sync transaction, so it is refused here, as an ordinary
	// invalid definition that CI also catches. Checked before the typed
	// decode so no error below can carry one.
	var doc any
	if yaml.Unmarshal(b, &doc) == nil && hasNUL(doc) {
		out.err = errors.New(`a NUL character (\0) is not allowed anywhere in a definition`)
		return out
	}
	var df definitionFile
	if err := decodeStrict(b, &df); err != nil {
		out.err = err
		return out
	}
	if err := checkHeader(df.File, kindDefinition, stem); err != nil {
		out.err = err
		return out
	}
	// Decoded a second time, loosely, for the top-level merge. Strictness was
	// already enforced on the typed decode above.
	var node struct {
		Spec map[string]any `yaml:"spec"`
	}
	if err := yaml.Unmarshal(b, &node); err != nil {
		out.err = err
		return out
	}
	// An explicit null would DELETE the parent's value in the top-level
	// merge (`tools: ~` dropping the parent's bound and its deny list), so a
	// child could widen by erasing. Omit a key to inherit it.
	for k, v := range node.Spec {
		if v == nil {
			out.err = fmt.Errorf("spec.%s: null is not allowed (omit the key to inherit the parent's)", k)
			return out
		}
	}
	out.spec, out.raw = df.Spec, node.Spec
	return out
}

// hasNUL reports a NUL in any key or string of a decoded YAML value.
func hasNUL(v any) bool {
	switch v := v.(type) {
	case string:
		return strings.ContainsRune(v, 0)
	case []any:
		return slices.ContainsFunc(v, hasNUL)
	case map[string]any:
		for k, x := range v {
			if hasNUL(k) || hasNUL(x) {
				return true
			}
		}
	case map[any]any:
		for k, x := range v {
			if hasNUL(k) || hasNUL(x) {
				return true
			}
		}
	}
	return false
}

// decodeStrict rejects an unknown key at any depth and a second document.
func decodeStrict(b []byte, out any) error {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(out); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("empty file")
		}
		return err
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("a definitions file must hold exactly one YAML document")
	}
	return nil
}

func checkHeader(f File, kind, stem string) error {
	var errs []error
	if f.APIVersion != apiVersion {
		errs = append(errs, fmt.Errorf("apiVersion %q: want %q", f.APIVersion, apiVersion))
	}
	if f.Kind != kind {
		errs = append(errs, fmt.Errorf("kind %q: want %q in this directory", f.Kind, kind))
	}
	if !nameRe.MatchString(f.Metadata.Name) {
		errs = append(errs, fmt.Errorf("metadata.name %q must match %s", f.Metadata.Name, nameRe))
	}
	if f.Metadata.Name != stem {
		errs = append(errs, fmt.Errorf("metadata.name %q must equal the file stem %q", f.Metadata.Name, stem))
	}
	return errors.Join(errs...)
}

func toSpec(merged map[string]any) (*Spec, error) {
	b, err := yaml.Marshal(merged)
	if err != nil {
		return nil, err
	}
	var s Spec
	if err := decodeStrict(b, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

func validateClient(name string, s ClientSpec, defs map[string]*parsed, results []Result) error {
	var errs []error
	if s.TokenRef != "" && (!envKeyRe.MatchString(s.TokenRef) || !strings.HasPrefix(s.TokenRef, "FLEET_CLIENT_TOKEN_")) {
		// Never echo it: this check exists to catch a pasted value.
		errs = append(errs, fmt.Errorf("tokenRef must be a secret KEY name FLEET_CLIENT_TOKEN_* matching %s, never a value (value not shown)", envKeyRe))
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
		// agent:<definition> is a hand-off's publisher (docs/adr/0082 slice 5).
		if n, ok := strings.CutPrefix(a, "agent:"); ok && nameRe.MatchString(n) {
			continue
		}
		if !loginRe.MatchString(a) {
			errs = append(errs, fmt.Errorf("actors.allow: %q is not a forge login or agent:<definition>", a))
		}
	}
	for _, d := range s.Definitions {
		i := slices.IndexFunc(results, func(r Result) bool { return r.Name == d })
		if i < 0 {
			errs = append(errs, fmt.Errorf("definitions: unknown definition %q", d))
			continue
		}
		r := results[i]
		if r.Abstract {
			errs = append(errs, fmt.Errorf("definitions: %q is abstract", d))
			continue
		}
		invokers := defs[d].spec.Invokers
		if r.Effective != nil {
			invokers = r.Effective.Invokers
		}
		if !slices.Contains(invokers, name) {
			errs = append(errs, fmt.Errorf("definitions: definition %q does not list client %q in invokers", d, name))
		}
	}
	return errors.Join(errs...)
}

// validate checks one spec against the fleet ceiling. The registry re-runs it
// on stored rows every sync, so a tightened ceiling revokes old versions.
// Required fields apply only to a non-abstract spec; every other rule applies
// to whatever is present.
func validate(name string, s *Spec) error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	need := func(present bool, field string) bool {
		if !present && !s.Abstract {
			bad("%s is required", field)
		}
		return present
	}

	// The provisioner names a definition's gateway key by its upper-cased name; "console" is
	// the repo sessions' shared key (provisioner/internal/k8s/credsecret.go gatewayKey).
	if name == "console" {
		bad(`definition name "console" is reserved for the repo sessions' shared llm-gateway key`)
	}
	// "definitions" is the suffix of the shared key a definition falls back to (docs/adr/0088 amendment).
	if name == "definitions" {
		bad(`definition name "definitions" is reserved for the shared llm-gateway key of definitions`)
	}
	if need(s.Audience != nil, "audience") && !slices.Contains(knownGroups, s.Audience.Group) {
		bad("audience.group %q is not a known group %v", s.Audience.Group, knownGroups)
	}
	for _, inv := range s.Invokers {
		if !nameRe.MatchString(inv) {
			bad("invokers: %q is not a client name", inv)
		}
	}
	if s.Embed != nil {
		seen := map[string]bool{}
		for _, o := range s.Embed.Origins {
			m := originRe.FindStringSubmatch(o)
			if m == nil || (m[1] != "bnei.dev" && !strings.HasSuffix(m[1], ".bnei.dev")) {
				bad("embed.origins: %q is not an exact same-site https:// origin (no path, no trailing /, no *, host bnei.dev or *.bnei.dev)", o)
			}
			if seen[o] {
				bad("embed.origins: duplicate %q", o)
			}
			seen[o] = true
		}
	}
	if c := s.Credentials; c != nil {
		if c.Vault != name {
			bad("credentials.vault %q must equal metadata.name %q", c.Vault, name)
		}
		// docs/adr/0065: the vault's own slug minimum, and the bridge
		// executor's reserved prefix (the provisioner's prune skips it).
		if len(c.Vault) < 3 {
			bad("credentials.vault %q must be at least 3 characters (a vault name)", c.Vault)
		}
		if strings.HasPrefix(c.Vault, "executor-") {
			bad("credentials.vault %q: the executor- prefix is reserved for the event bridge's executor", c.Vault)
		}
		if strings.HasPrefix(c.Vault, "owner-") {
			bad("credentials.vault %q: the owner- prefix is reserved for repo pods' vaults (docs/adr/0075)", c.Vault)
		}
		if len(c.Services) == 0 {
			bad("credentials.services must not be empty")
		}
		seen := map[string]bool{}
		for _, svc := range c.Services {
			if !slices.Contains(serviceHosts, svc.Host) {
				bad("credentials.services: host %q is not in %v", svc.Host, serviceHosts)
			}
			if seen[svc.Host] {
				bad("credentials.services: duplicate host %q", svc.Host)
			}
			seen[svc.Host] = true
			if !envKeyRe.MatchString(svc.Secret) {
				bad("credentials.services[%s].secret must be a secret KEY name matching %s (value not shown)", svc.Host, envKeyRe)
			} else if strings.HasPrefix(svc.Secret, "AGENT_VAULT_") || strings.HasPrefix(svc.Secret, "FLEET_VAULT_") || strings.HasPrefix(svc.Secret, "GITHUB_APP_") {
				bad("credentials.services[%s].secret %q is the provisioner's own key, never a definition's", svc.Host, svc.Secret)
			}
			switch svc.Host {
			case "api.anthropic.com":
				if len(svc.Paths) > 0 {
					bad("credentials.services: host api.anthropic.com takes no paths")
				}
				if strings.HasPrefix(svc.Secret, "GH_") {
					bad("credentials.services[api.anthropic.com].secret %q: a GH_ key is a GitHub credential", svc.Secret)
				}
			case ForgeGit, ForgeAPI:
				// docs/adr/0065 §1: a GitHub key is bound to its vault by name,
				// so no definition can name another's PAT (the provisioner
				// re-checks this).
				if want := "GH_" + strings.ToUpper(strings.ReplaceAll(c.Vault, "-", "_")); svc.Secret != want {
					bad("credentials.services[%s].secret must be %s (GH_ + the vault name), not %q", svc.Host, want, svc.Secret)
				}
				if len(svc.Paths) == 0 {
					bad("credentials.services: host %s needs at least one path", svc.Host)
				}
				for _, p := range svc.Paths {
					if !validServicePath(svc.Host, p, c.ReadOnly) {
						bad("credentials.services[%s].paths: %q must be exactly /<owner>/<repo>/* or /<owner>/<repo>.git/* (forge-api: /repos/<owner>/<repo>/*; a credentials.readOnly vault takes only /<owner>/<repo>.git/* and forge-api /repos/<owner>/<repo>/{actions,statuses,git/refs}/*)", svc.Host, p)
					}
				}
			}
		}
	}
	// docs/adr/0065: after P3 a definition pod's model credential is the
	// vault's, a GitHub credential exists only in push mode or read-only in
	// none mode (docs/adr/0082 slice 5: the vault mints read scopes), and every GitHub
	// path names the one repo the warm binds repos.url to. On Forgejo, push
	// mode is the way to a feature branch and a PR opened with tea: the bot is
	// a write collaborator and the default branch is protected (docs/adr/0086,
	// amended 2026-12-07). git.branch is only checked non-empty.
	if !s.Abstract {
		if need(s.Credentials != nil, "credentials") && usesClaude(s.Model) && !slices.ContainsFunc(s.Credentials.Services, func(x Service) bool { return x.Host == "api.anthropic.com" }) {
			bad("credentials need an api.anthropic.com service: a definition pod's model credential is the vault's")
		}
		var gh, git bool
		if s.Credentials != nil {
			for _, x := range s.Credentials.Services {
				gh = gh || x.Host == ForgeGit || x.Host == ForgeAPI
				git = git || x.Host == ForgeGit
			}
			if len(repoSet(s.Credentials)) > 1 && !s.Credentials.ReadOnly {
				bad("credentials: every forge / forge-api path must name one <owner>/<repo>")
			}
		}
		if s.Git != nil {
			ro := s.Credentials != nil && s.Credentials.ReadOnly
			if gh && s.Git.Mode == "pr" && !ro {
				bad("credentials: forge / forge-api services need git.mode push or none, or credentials.readOnly: true in pr mode (a pr-mode pod holds no forge write credential)")
			}
			if ro && s.Git.Mode == "push" {
				bad("credentials.readOnly cannot be set with git.mode push (a push pod holds the write token)")
			}
			if s.Git.Mode == "push" && !git {
				bad("git.mode push needs a forge credentials service")
			}
		}
	}
	if need(s.Workspace != nil, "workspace") {
		if s.Workspace.Kind != "repo" {
			bad(`workspace.kind %q: only "repo" is supported`, s.Workspace.Kind)
		}
		if !repoRe.MatchString(s.Workspace.Repo) {
			bad("workspace.repo %q must match %s", s.Workspace.Repo, repoRe)
		}
	}
	if need(s.Git != nil, "git") {
		g := s.Git
		if g.Mode != "pr" && g.Mode != "push" && g.Mode != "none" {
			bad(`git.mode %q: want "pr", "push" or "none"`, g.Mode)
		}
		if g.Mode == "push" && g.Branch == "" {
			bad("git.branch is required when git.mode is push")
		}
		if g.Identity == nil {
			bad("git.identity is required")
		} else {
			if g.Identity.Name == "" || strings.IndexFunc(g.Identity.Name, unicode.IsControl) >= 0 {
				bad("git.identity.name must be non-empty with no control characters")
			}
			if !emailRe.MatchString(g.Identity.Email) {
				bad("git.identity.email %q is not an email address", g.Identity.Email)
			}
		}
	}
	// Optional (docs/adr/0077): absent, the session passes no model and
	// Claude Code picks. Present, it is bounded as before.
	if s.Model != nil {
		checkAllow(&errs, "model", s.Model.Default, s.Model.Allow, ModelCeiling, nil)
	}
	if need(s.Thinking != nil, "thinking") && !slices.Contains(EffortLevels, s.Thinking.Default) {
		bad("thinking.default %q is not an effort level %v", s.Thinking.Default, EffortLevels)
	}
	if need(s.Mode != nil, "mode") {
		checkAllow(&errs, "mode", s.Mode.Default, s.Mode.Allow, ModeCeiling, skipsCanUseTool)
	}
	if s.SystemPrompt != nil && len(s.SystemPrompt.Append) > maxSystemPrompt {
		bad("systemPrompt.append is %d bytes, over %d", len(s.SystemPrompt.Append), maxSystemPrompt)
	}
	seenSkill := map[string]bool{}
	for _, sk := range s.Skills {
		if !skillRe.MatchString(sk) || seenSkill[sk] {
			bad("skills: %q must match %s, once", sk, skillRe)
		}
		seenSkill[sk] = true
	}
	// tools and lifecycle are required: an absent bound is no
	// bound (nil tools would mean the SDK's whole default tool set).
	if need(s.Tools != nil, "tools") {
		if len(s.Tools.Allow) == 0 && !s.Abstract {
			bad("tools.allow must not be empty")
		}
		for _, t := range s.Tools.Allow {
			m := toolAllow.FindStringSubmatch(t)
			switch {
			case m == nil:
				bad("tools.allow: %q is not Tool or Tool(specifier)", t)
			case !slices.Contains(toolCeiling, m[1]):
				bad("tools.allow: %q is not in the tool ceiling %v", t, toolCeiling)
			case m[1] == "Bash" && !validBashSpecifier(m[3]):
				bad("tools.allow: %q: Bash needs a literal command prefix (`Bash(git add:*)`): no other *, no leading space", t)
			}
		}
		for _, t := range s.Tools.Deny {
			if !toolDeny.MatchString(t) {
				bad("tools.deny: %q is not Tool or Tool(specifier)", t)
			}
		}
	}
	if need(len(s.SidecarTools) > 0, "sidecarTools") {
		for _, t := range s.SidecarTools {
			if !slices.Contains(sidecarCeiling, t) {
				bad("sidecarTools: %q is not in %v", t, sidecarCeiling)
			}
		}
	}
	if need(s.Lifecycle != nil, "lifecycle") {
		checkList(&errs, "lifecycle", s.Lifecycle.Allow, lifecycles)
		if slices.Contains(s.Lifecycle.Allow, "standing") {
			validateStanding(&errs, s)
		}
	}
	validateReach(&errs, s)
	validatePersona(&errs, s)
	if s.Output != nil {
		if err := checkOutputSchema(s.Output.Schema); err != nil {
			bad("output.schema: %v", err)
		}
	}
	if o := s.Owns; o != nil {
		shapeList(&errs, "owns.repos", o.Repos, "")
		shapeList(&errs, "owns.components", o.Components, "")
		shapeList(&errs, "owns.subjects", o.Subjects, "")
		shapeList(&errs, "owns.types", o.Types, "")
		// owns may leave types empty (it routes by repo or component): core's
		// own bridge subscription never carries the human-facing types.
		humanFacing(&errs, "owns", o.Types, o.Subjects)
	}
	if sub := s.Subscribes; sub != nil {
		// Subjects are the bridge's globs (* and ?), types are prefixes.
		shapeList(&errs, "subscribes.subjects", sub.Subjects, "[]{}\\")
		shapeList(&errs, "subscribes.types", sub.Types, "*?[]{}\\")
		if len(sub.Types) == 0 {
			bad("subscribes.types must not be empty: an empty list matches every type, the human-facing ones included")
		}
		humanFacing(&errs, "subscribes", sub.Types, sub.Subjects)
	}
	if t := s.Trust; t != nil {
		validateTrust(&errs, s, t)
	}
	if r := s.Resources; r != nil {
		if m := cpuRe.FindStringSubmatch(r.CPU); m == nil {
			bad("resources.cpu %q must be cores or millicores", r.CPU)
		} else if n, _ := strconv.Atoi(m[1]); (m[2] == "" && n*1000 > maxMilliCPU) || (m[2] == "m" && n > maxMilliCPU) {
			bad("resources.cpu %q is over %dm", r.CPU, maxMilliCPU)
		}
		if m := memoryRe.FindStringSubmatch(r.Memory); m == nil {
			bad("resources.memory %q must be <n>Mi or <n>Gi", r.Memory)
		} else if n, _ := strconv.Atoi(m[1]); (m[2] == "Gi" && n*1024 > maxMemoryMi) || (m[2] == "Mi" && n > maxMemoryMi) {
			bad("resources.memory %q is over %dMi", r.Memory, maxMemoryMi)
		}
	}
	if need(s.Limits != nil, "limits") {
		l := s.Limits
		if l.MaxTurns < 1 || l.MaxTurns > maxTurns {
			bad("limits.maxTurns %d must be 1-%d", l.MaxTurns, maxTurns)
		}
		if d, err := time.ParseDuration(l.Timeout); err != nil || d <= 0 || d > maxTimeout {
			bad("limits.timeout %q must be a duration in (0, %s]", l.Timeout, maxTimeout)
		}
		if d, err := time.ParseDuration(l.StartupBudget); err != nil || d <= 0 || d > maxStartupBudget {
			bad("limits.startupBudget %q must be a duration in (0, %s]", l.StartupBudget, maxStartupBudget)
		}
		if l.Concurrency < 1 {
			bad("limits.concurrency %d must be >= 1", l.Concurrency)
		}
		if l.MaxParks != nil && *l.MaxParks < 1 {
			bad("limits.maxParks %d must be a positive integer", *l.MaxParks)
		}
		if l.AnswerTimeout != "" {
			if d, err := time.ParseDuration(l.AnswerTimeout); err != nil || d <= 0 || d > maxAnswerTimeout {
				bad("limits.answerTimeout %q must be a duration in (0, %s]", l.AnswerTimeout, maxAnswerTimeout)
			}
		}
	}
	return errors.Join(errs...)
}

// validateReach is docs/adr/0084 §6: a character's reach tools and what each needs. spawns, limits.spawns and
// cluster.logNamespaces belong to a standing definition.
func validateReach(errs *[]error, s *Spec) {
	bad := func(format string, a ...any) { *errs = append(*errs, fmt.Errorf(format, a...)) }
	standing := s.Lifecycle != nil && slices.Contains(s.Lifecycle.Allow, "standing")
	if s.Abstract {
		return // a parent's grants are judged on the child that inherits them
	}
	readsOK := standing || s.Responder()
	for _, t := range s.SidecarTools {
		if slices.Contains(reachTools, t) && !standing {
			bad("sidecarTools: %q is a standing character's tool (lifecycle standing)", t)
		}
		if slices.Contains(readTools, t) && !readsOK {
			bad("sidecarTools: %q is a standing character's or a first responder's tool (lifecycle standing, or trust.untrusted B)", t)
		}
	}
	has := func(t string) bool { return slices.Contains(s.SidecarTools, t) }
	if s.Spawns != nil {
		if !standing {
			bad("spawns: only a standing definition may spawn")
		}
		if len(s.Spawns.Allow) == 0 {
			bad("spawns.allow must not be empty")
		}
		shapeList(errs, "spawns.allow", s.Spawns.Allow, "")
		for _, d := range s.Spawns.Allow {
			if !nameRe.MatchString(d) {
				bad("spawns.allow: %q is not a definition name", d)
			}
		}
	}
	if has("spawn_worker") && s.Spawns == nil {
		bad("sidecarTools: spawn_worker needs spawns.allow")
	}
	if has("wait_for_result") && !has("spawn_worker") {
		bad("sidecarTools: wait_for_result needs spawn_worker")
	}
	if has("open_issue") && (s.Owns == nil || len(s.Owns.Repos) == 0) {
		bad("sidecarTools: open_issue needs owns.repos")
	}
	if has("kubectl_read") && (s.Cluster == nil || !s.Cluster.Read) {
		bad("sidecarTools: kubectl_read needs cluster.read")
	}
	if has("view_logs") && (s.Cluster == nil || len(s.Cluster.LogNamespaces)+len(s.Cluster.LogJobs) == 0) {
		bad("sidecarTools: view_logs needs cluster.logNamespaces or cluster.logJobs")
	}
	if s.Cluster != nil && len(s.Cluster.LogJobs) > 0 {
		if !readsOK {
			bad("cluster.logJobs: only a standing definition or a first responder may read logs")
		}
		shapeList(errs, "cluster.logJobs", s.Cluster.LogJobs, "")
		for _, j := range s.Cluster.LogJobs {
			if !dns1123Label.MatchString(j) {
				bad("cluster.logJobs: %q is not a plain job label", j)
			}
		}
	}
	if s.Cluster != nil && len(s.Cluster.LogNamespaces) > 0 {
		if !readsOK {
			bad("cluster.logNamespaces: only a standing definition or a first responder may read logs")
		}
		shapeList(errs, "cluster.logNamespaces", s.Cluster.LogNamespaces, "")
		for _, n := range s.Cluster.LogNamespaces {
			if !dns1123Label.MatchString(n) {
				bad("cluster.logNamespaces: %q is not a namespace name", n)
			}
		}
	}
	if l := s.Limits; l != nil && l.TurnsPerDay != 0 {
		if !standing {
			bad("limits.turnsPerDay: only a standing definition has a daily turn budget")
		}
		if l.TurnsPerDay < 0 || l.TurnsPerDay > 10000 {
			bad("limits.turnsPerDay must be 1-10000 (0 is the default)")
		}
	}
	if l := s.Limits; l != nil && l.Spawns != nil {
		if s.Spawns == nil {
			bad("limits.spawns needs spawns.allow")
		}
		if x := l.Spawns; x.Concurrent < 0 || x.Concurrent > 10 || x.PerHour < 0 || x.PerHour > 100 || x.PerDay < 0 || x.PerDay > 500 {
			bad("limits.spawns: concurrent 0-10, perHour 0-100, perDay 0-500 (0 is the default)")
		}
	}
}

// spawnTargets is the cross-definition half of validateReach: every spawns.allow entry names a valid, single-shot
// definition that is not a first responder or a character, and not the spawner itself.
func spawnTargets(results []Result) {
	by := map[string]Result{}
	for _, r := range results {
		by[r.Name] = r
	}
	for i, r := range results {
		if r.Err != nil || r.Effective == nil || r.Effective.Spawns == nil {
			continue
		}
		var errs []error
		for _, d := range r.Effective.Spawns.Allow {
			t, ok := by[d]
			switch {
			case d == r.Name:
				errs = append(errs, fmt.Errorf("spawns.allow: %q is the spawner itself", d))
			case !ok || t.Err != nil || t.Effective == nil || t.Abstract:
				errs = append(errs, fmt.Errorf("spawns.allow: %q is not a valid definition", d))
			case t.Effective.Lifecycle == nil || !slices.Equal(t.Effective.Lifecycle.Allow, []string{"single-shot"}):
				errs = append(errs, fmt.Errorf("spawns.allow: %q must be single-shot only", d))
			case t.Effective.Responder():
				errs = append(errs, fmt.Errorf("spawns.allow: %q is a first responder, started by an alert", d))
			}
		}
		if len(errs) > 0 {
			results[i].Err = errors.Join(errs...)
			results[i].Effective = nil
		}
	}
}

// validateStanding is docs/adr/0084 §2: a character is trusted for life, so it is never mixed with another
// lifecycle, declares no trust.untrusted, and neither owns nor subscribes to an untrusted event type.
func validateStanding(errs *[]error, s *Spec) {
	bad := func(format string, a ...any) { *errs = append(*errs, fmt.Errorf(format, a...)) }
	if len(s.Lifecycle.Allow) != 1 {
		bad("lifecycle: standing must be the only lifecycle, got %v", s.Lifecycle.Allow)
	}
	if s.Trust != nil && s.Trust.Untrusted != "" {
		bad("trust.untrusted: a standing definition receives only trusted input (docs/adr/0084 §2)")
	}
	var types []string
	if s.Subscribes != nil {
		types = append(types, s.Subscribes.Types...)
	}
	if s.Owns != nil {
		types = append(types, s.Owns.Types...)
	}
	// ponytail: dev.bnei.github.* passes here, but T2/T3 GitHub subjects (strangers' text) must still be filtered at
	// delivery (ADR-0084 §2 slice 4/5); this load-time check is not full trust enforcement.
	for _, t := range types {
		if events.UntrustedReaches(t) {
			bad("a standing definition's event types: %q reaches the untrusted types %v", t, events.UntrustedTypes)
		}
	}
}

// OutputSchemaJSON is the compact JSON of a definition's output.schema, "" when
// it has none (docs/adr/0070 §3). json.Marshal sorts map keys, so the bytes
// are stable.
func OutputSchemaJSON(s *Spec) (string, error) {
	if s.Output == nil {
		return "", nil
	}
	b, err := json.Marshal(s.Output.Schema)
	return string(b), err
}

// checkOutputSchema: the schema compiles, its root is `type: object`, and it
// is at most 64 KiB encoded (docs/adr/0070 §3).
func checkOutputSchema(schema map[string]any) error {
	if len(schema) == 0 {
		return errors.New("is required when output is set")
	}
	b, err := json.Marshal(schema)
	if err != nil {
		return err
	}
	if len(b) > maxOutputSchema {
		return fmt.Errorf("is %d bytes, over %d", len(b), maxOutputSchema)
	}
	if schema["type"] != "object" {
		return errors.New(`root must be "type": "object"`)
	}
	// Only 2020-12: under draft-07 a sibling $ref would override the root type.
	if d, ok := schema["$schema"]; ok && d != "https://json-schema.org/draft/2020-12/schema" {
		return errors.New(`$schema, when set, must be "https://json-schema.org/draft/2020-12/schema"`)
	}
	if localRefsOnly(schema) != nil {
		return errors.New("$ref must be a local #-pointer; external references are refused")
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
	if err != nil {
		return err
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	// No schemes registered: every external load (file://, http://) fails.
	c.UseLoader(jsonschema.SchemeURLLoader{})
	if err := c.AddResource("output.json", doc); err != nil {
		return err
	}
	if _, err := c.Compile("output.json"); err != nil {
		return fmt.Errorf("does not compile: %w", err)
	}
	return nil
}

// localRefsOnly errors on any $ref or $dynamicRef string that is not a "#..."
// pointer. It never echoes the reference.
func localRefsOnly(v any) error {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			if str, ok := x.(string); ok && (k == "$ref" || k == "$dynamicRef") && !strings.HasPrefix(str, "#") {
				return errors.New("external ref")
			}
			if err := localRefsOnly(x); err != nil {
				return err
			}
		}
	case []any:
		for _, x := range t {
			if err := localRefsOnly(x); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkAllow(errs *[]error, field, def string, allow, ceiling, byName []string) {
	if len(allow) == 0 {
		*errs = append(*errs, fmt.Errorf("%s.allow must not be empty", field))
	}
	for _, v := range allow {
		switch {
		case slices.Contains(byName, v):
			*errs = append(*errs, fmt.Errorf("%s.allow: %q skips canUseTool and is never allowed for a definition", field, v))
		case !slices.Contains(ceiling, v):
			*errs = append(*errs, fmt.Errorf("%s.allow: %q is not in the fleet ceiling %v", field, v, ceiling))
		}
	}
	if !slices.Contains(allow, def) {
		*errs = append(*errs, fmt.Errorf("%s.default %q is not in %s.allow", field, def, field))
	}
}

func checkList(errs *[]error, field string, allow, ceiling []string) {
	if len(allow) == 0 {
		*errs = append(*errs, fmt.Errorf("%s.allow must not be empty", field))
	}
	for _, v := range allow {
		if !slices.Contains(ceiling, v) {
			*errs = append(*errs, fmt.Errorf("%s.allow: %q is not in %v", field, v, ceiling))
		}
	}
}

// validBashSpecifier: a literal command, optionally ending in one ":*". Any
// other * (`Bash(**)`, `Bash(*:*)`) or a leading space (`Bash( *)`) is
// unscoped Bash by another name.
//
// ponytail: shape only, a typo guard and not a sandbox. `Bash(sh:*)`,
// `Bash(make:*)` and `Bash(git push:*)` (`--receive-pack`) all pass, and no
// denylist of command words could be complete. The gate is canUseTool, which
// asks on every Bash match until P4's sidecar allowlist and argument check
// exist (docs/adr/0062 §7).
func validBashSpecifier(spec string) bool {
	cmd := strings.TrimSuffix(spec, ":*")
	return cmd != "" && cmd == strings.TrimSpace(cmd) && !strings.Contains(cmd, "*")
}

// humanFacing refuses a type prefix that can reach the human-facing events,
// and a subject glob aimed at their threads (infra-bootstrap ADR-0066 §4,
// docs/adr/0078 §4): an agent woken by its own wait loops, and a game event's
// text becomes a prompt. The types are the fence; a match-all subject is fine.
func humanFacing(errs *[]error, field string, types, subjects []string) {
	for _, t := range types {
		if events.TypeReaches(t) {
			*errs = append(*errs, fmt.Errorf("%s.types: %q reaches the human-facing types %v", field, t, events.ReservedTypes))
		}
	}
	for _, g := range subjects {
		if events.SubjectReaches(g) {
			*errs = append(*errs, fmt.Errorf("%s.subjects: %q can match the human-facing subjects %v", field, g, events.ReservedSubjects))
		}
	}
}

// shapeList: non-empty strings, no duplicates, none of the forbidden runes or
// whitespace.
func shapeList(errs *[]error, field string, list []string, forbidden string) {
	seen := map[string]bool{}
	for _, v := range list {
		switch {
		case v == "":
			*errs = append(*errs, fmt.Errorf("%s: empty string", field))
		case seen[v]:
			*errs = append(*errs, fmt.Errorf("%s: duplicate %q", field, v))
		case strings.ContainsAny(v, forbidden) || strings.IndexFunc(v, unicode.IsSpace) >= 0:
			*errs = append(*errs, fmt.Errorf("%s: %q contains a character outside the allowed pattern syntax", field, v))
		}
		seen[v] = true
	}
}

// validServicePath enforces spike 3: the vault matches by prefix with no
// normalisation, so a path must be anchored, end in exactly one "/*", and
// carry no "." / ".." segment and no "%".
func validServicePath(host, p string, readOnly bool) bool {
	re := githubPath
	switch {
	case host == ForgeAPI && readOnly:
		re = apiReadPath
	case host == ForgeAPI:
		re = apiPath
	case readOnly:
		re = githubReadPath
	}
	if !re.MatchString(p) {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// repoSet is every "<owner>/<repo>" a spec's well-shaped GitHub paths name.
func repoSet(c *Credentials) map[string]bool {
	out := map[string]bool{}
	if c == nil {
		return out
	}
	for _, svc := range c.Services {
		for _, p := range svc.Paths {
			if !validServicePath(svc.Host, p, c.ReadOnly) {
				continue
			}
			seg := strings.Split(p, "/") // "", owner, repo[.git], "*"
			switch svc.Host {
			case ForgeAPI:
				seg = seg[1:] // "", "repos", owner, repo, "*"
			case ForgeGit:
			default:
				continue
			}
			out[seg[1]+"/"+strings.TrimSuffix(seg[2], ".git")] = true
		}
	}
	return out
}

// GitHubRepo is the one "<owner>/<repo>" a valid spec's GitHub credentials
// name, "" when it has none (docs/adr/0065 §6: the warm binds repos.url to it).
func GitHubRepo(c *Credentials) string {
	set := repoSet(c)
	if len(set) != 1 { // a read-only vault may list many repos; none of them is "the" bound one
		return ""
	}
	for r := range set {
		return r
	}
	return ""
}

// islandWorkspaces refuses a definition that shares its workspace repo with an
// island definition (one listing embed.origins) without listing origins itself
// (docs/adr/0068 §4). The worker's script-write ask is on per definition
// (AgentSpec.script_ask), so a second definition on the same space without it
// could write the scripts the first one's host would run.
func islandWorkspaces(results []Result) {
	island := map[string]string{}
	for _, r := range results {
		if e := r.Effective; e != nil && !r.Abstract && e.Workspace != nil && e.Embed != nil && len(e.Embed.Origins) > 0 {
			island[e.Workspace.Repo] = r.Name
		}
	}
	for i, r := range results {
		e := r.Effective
		if e == nil || r.Abstract || e.Workspace == nil || (e.Embed != nil && len(e.Embed.Origins) > 0) {
			continue
		}
		if owner, ok := island[e.Workspace.Repo]; ok {
			results[i].Err = fmt.Errorf("workspace.repo %q is served to an island host by %q: list embed.origins here too, or use another repo", e.Workspace.Repo, owner)
			results[i].Effective = nil
		}
	}
}

// validateTrust: trust.untrusted is B or C, and a first responder (B) is what ADR-0086 §3 says it is: single-shot
// only, a typed output, subscribing to alerts, and no GitHub write in its git mode.
func validateTrust(errs *[]error, s *Spec, t *Trust) {
	bad := func(format string, a ...any) { *errs = append(*errs, fmt.Errorf(format, a...)) }
	switch t.Untrusted {
	case "", "C":
	case "B":
		if s.Lifecycle == nil || len(s.Lifecycle.Allow) != 1 || s.Lifecycle.Allow[0] != "single-shot" {
			bad("trust.untrusted B: lifecycle.allow must be exactly [single-shot]")
		}
		if s.Output == nil {
			bad("trust.untrusted B: output.schema is required (the responder's typed union)")
		}
		if s.Subscribes == nil {
			bad("trust.untrusted B: subscribes is required (the alerts it answers)")
		} else if len(s.Subscribes.Subjects) > 0 {
			// The alert webhook has no bridge subject to match, so a filter would file its alerts twice (ADR-0086 §4).
			bad("trust.untrusted B: subscribes.subjects is not allowed, a responder answers by event type")
		}
		// git.mode none mints a read-only github.com key (docs/adr/0075); push and pr hold a write.
		if s.Git == nil || s.Git.Mode != "none" {
			bad("trust.untrusted B: git.mode must be none, a responder holds no GitHub write")
		}
	default:
		bad("trust.untrusted %q must be B or C", t.Untrusted)
	}
	if t.Scale != nil && (t.Scale.Min < 0 || t.Scale.Max < t.Scale.Min || t.Scale.Max > 50) {
		bad("trust.scale: need 0 <= min <= max <= 50")
	}
}

// relationKinds is ADR-0084 amendment A2's closed set of relation kinds.
var relationKinds = []string{"friend", "mentor", "rival", "family", "colleague"}

// validatePersona is ADR-0084 amendment A2: every field bounded, home checked by syntax only (the game resolves it),
// and no control character in a text, since the game shows them.
func validatePersona(errs *[]error, s *Spec) {
	p := s.Persona
	if p == nil {
		return
	}
	if s.Lifecycle == nil || !slices.Contains(s.Lifecycle.Allow, "standing") {
		*errs = append(*errs, errors.New("persona: only a standing definition is a character"))
	}
	bad := func(format string, a ...any) { *errs = append(*errs, fmt.Errorf("persona."+format, a...)) }
	text := func(field, v string, max int, required bool) {
		switch n := utf8.RuneCountInString(v); {
		case required && strings.TrimSpace(v) == "":
			bad("%s is required", field)
		case n > max:
			bad("%s is %d characters, at most %d", field, n, max)
		case !utf8.ValidString(v) || strings.ContainsFunc(v, unicode.IsControl):
			bad("%s must be valid text with no control characters", field)
		}
	}
	text("display_name", p.DisplayName, 40, true)
	text("role", p.Role, 80, false)
	if len(p.Traits) > 8 {
		bad("traits has %d entries, at most 8", len(p.Traits))
	}
	for i, t := range p.Traits {
		text(fmt.Sprintf("traits[%d]", i), t, 40, true)
	}
	if p.Portrait != "" && !portraitRe.MatchString(p.Portrait) {
		bad("portrait %q must be an atlas or asset id matching %s, never a URL", p.Portrait, portraitRe)
	}
	if len(p.Home) > 80 || !homeRe.MatchString(p.Home) {
		bad("home %q must be world, village:<id> or building:<atlas id> (a-z, 0-9, -; at most 80 characters)", p.Home)
	}
	if len(p.Relations) > 16 {
		bad("relations has %d entries, at most 16", len(p.Relations))
	}
	for i, r := range p.Relations {
		if !nameRe.MatchString(r.To) {
			bad("relations[%d].to %q is not a definition name", i, r.To)
		}
		if !slices.Contains(relationKinds, r.Kind) {
			bad("relations[%d].kind %q must be one of %v", i, r.Kind, relationKinds)
		}
	}
}

// usesClaude: a pod needs the vault's api.anthropic.com credential when it
// may run a Claude model: no model set (Claude Code picks) or a claude-* id in
// default/allow. A gateway-only model rides the sidecar's gateway route.
func usesClaude(m *Model) bool {
	if m == nil {
		return true
	}
	return strings.HasPrefix(m.Default, "claude-") || slices.ContainsFunc(m.Allow, func(id string) bool { return strings.HasPrefix(id, "claude-") })
}
