package definitions

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"
)

const baseYAML = `apiVersion: fleet.bnei.dev/v1alpha1
kind: AgentDefinition
metadata: { name: base }
spec:
  abstract: true
  model: { default: claude-opus-5, allow: [claude-opus-5] }
  thinking: { default: medium }
  mode: { default: default, allow: [default, plan] }
  tools: { allow: [Read], deny: ["Edit(.git/**)"] }
  sidecarTools: [AskUserQuestion]
  lifecycle: { allow: [resident] }
  limits: { maxTurns: 10, timeout: 30m, concurrency: 1, startupBudget: 3m }
`

// childYAML renders a definition extending base. kv overrides a top-level
// spec key; an empty value drops it. Keys are rendered once each, because
// YAML itself rejects a duplicate mapping key.
func childYAML(name string, kv map[string]string) string {
	spec := map[string]string{
		"extends":   "base",
		"audience":  "{ group: platform-admins }",
		"workspace": "{ kind: repo, repo: dream-analyst }",
		"git":       "{ mode: pr, identity: { name: a, email: a@b.c } }",
		// docs/adr/0065: the model credential is the vault's.
		"credentials": "{ vault: " + name + ", services: [{ host: api.anthropic.com, secret: CLAUDE_CODE_OAUTH_TOKEN }] }",
	}
	for k, v := range kv {
		spec[k] = v
	}
	keys := make([]string, 0, len(spec))
	for k := range spec {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("apiVersion: fleet.bnei.dev/v1alpha1\nkind: AgentDefinition\nmetadata: { name: " + name + " }\nspec:\n")
	for _, k := range keys {
		if spec[k] != "" {
			b.WriteString("  " + k + ": " + spec[k] + "\n")
		}
	}
	return b.String()
}

func load(t *testing.T, files map[string]string) (map[string]Result, []error) {
	t.Helper()
	in := map[string][]byte{}
	for p, c := range files {
		in[p] = []byte(c)
	}
	results, fileErrs := Load(in)
	out := map[string]Result{}
	for _, r := range results {
		out[r.Name] = r
	}
	return out, fileErrs
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// One child of a valid base per row; want "" means valid, else a substring of
// the child's error. Every rule is judged on the EFFECTIVE spec, so a widening
// in a child of a valid parent must still fail.
func TestLoad_ChildRules(t *testing.T) {
	const push = "{ mode: push, branch: main, identity: { name: a, email: a@b.c } }"
	const none = "{ mode: none, identity: { name: a, email: a@b.c } }"
	cases := []struct {
		name string
		kv   map[string]string
		want string
	}{
		{"valid", nil, ""},
		// widening at the effective spec
		// docs/adr/0076 §1: auto is the fleet's, the worker runs the SDK in default.
		{"auto is accepted", map[string]string{"mode": "{ default: auto, allow: [auto, default, plan] }"}, ""},
		{"acceptEdits by name", map[string]string{"mode": "{ default: default, allow: [default, acceptEdits] }"}, `"acceptEdits" skips canUseTool`},
		{"bypassPermissions by name", map[string]string{"mode": "{ default: default, allow: [bypassPermissions, default] }"}, `"bypassPermissions" skips canUseTool`},
		{"dontAsk outside the ceiling", map[string]string{"mode": "{ default: default, allow: [default, dontAsk] }"}, `"dontAsk" is not in the fleet ceiling`},
		{"mode default not allowed", map[string]string{"mode": "{ default: plan, allow: [default] }"}, "mode.default"},
		{"tool outside ceiling", map[string]string{"tools": "{ allow: [WebFetch] }"}, "WebFetch"},
		{"bare Bash", map[string]string{"tools": "{ allow: [Bash] }"}, "literal command prefix"},
		{"Bash star", map[string]string{"tools": `{ allow: ["Bash(*)"] }`}, "literal command prefix"},
		{"Bash colon star", map[string]string{"tools": `{ allow: ["Bash(:*)"] }`}, "literal command prefix"},
		{"Bash with prefix ok", map[string]string{"tools": `{ allow: ["Bash(git add:*)"] }`}, ""},
		{"Bash double star", map[string]string{"tools": `{ allow: ["Bash(**)"] }`}, "literal command prefix"},
		{"Bash star colon star", map[string]string{"tools": `{ allow: ["Bash(*:*)"] }`}, "literal command prefix"},
		{"Bash leading space", map[string]string{"tools": `{ allow: ["Bash( *)"] }`}, "literal command prefix"},
		{"Bash inner star", map[string]string{"tools": `{ allow: ["Bash(git * push:*)"] }`}, "literal command prefix"},
		{"Bash exact command ok", map[string]string{"tools": `{ allow: ["Bash(git status)"] }`}, ""},
		// erasing a parent's bound: null and absence both fail
		{"tools null", map[string]string{"tools": "~"}, "spec.tools: null is not allowed"},
		{"lifecycle null", map[string]string{"lifecycle": "null"}, "spec.lifecycle: null"},
		{"resources null", map[string]string{"resources": "~"}, "spec.resources: null"},
		{"tools empty allow", map[string]string{"tools": "{ allow: [] }"}, "tools.allow must not be empty"},
		{"sidecar tool outside ceiling", map[string]string{"sidecarTools": "[expose]"}, "expose"},
		{"draft_card in ceiling", map[string]string{"sidecarTools": "[AskUserQuestion, draft_card]"}, ""},
		{"submit_review in ceiling", map[string]string{"sidecarTools": "[AskUserQuestion, submit_review]"}, ""},
		{"memory_write in ceiling", map[string]string{"sidecarTools": "[AskUserQuestion, memory_write]"}, ""},
		{"thinking ultra", map[string]string{"thinking": "{ default: ultra }"}, "thinking.default"},
		{"thinking xhigh", map[string]string{"thinking": "{ default: xhigh }"}, ""},
		{"model outside ceiling", map[string]string{"model": "{ default: gpt-5, allow: [gpt-5] }"}, "gpt-5"},
		{"model default not allowed", map[string]string{"model": "{ default: claude-sonnet-5, allow: [claude-opus-5] }"}, "model.default"},
		{"unknown group", map[string]string{"audience": "{ group: everyone }"}, "audience.group"},
		{"missing audience", map[string]string{"audience": ""}, "audience is required"},
		{"missing workspace", map[string]string{"workspace": ""}, "workspace is required"},
		{"scratch workspace", map[string]string{"workspace": "{ kind: scratch, repo: x }"}, "workspace.kind"},
		{"bad repo name", map[string]string{"workspace": "{ kind: repo, repo: ../x }"}, "workspace.repo"},
		{"push without branch", map[string]string{"git": "{ mode: push, identity: { name: a, email: a@b.c } }"}, "git.branch"},
		{"bad git mode", map[string]string{"git": "{ mode: merge, identity: { name: a, email: a@b.c } }"}, "git.mode"},
		{"bad email", map[string]string{"git": "{ mode: pr, identity: { name: a, email: nope } }"}, "identity.email"},
		{"no identity", map[string]string{"git": "{ mode: pr }"}, "git.identity"},
		// embed origins
		{"origin http", map[string]string{"embed": `{ origins: ["http://opus.bnei.dev"] }`}, "embed.origins"},
		{"origin path", map[string]string{"embed": `{ origins: ["https://opus.bnei.dev/x"] }`}, "embed.origins"},
		{"origin trailing slash", map[string]string{"embed": `{ origins: ["https://opus.bnei.dev/"] }`}, "embed.origins"},
		{"origin wildcard", map[string]string{"embed": `{ origins: ["https://*.bnei.dev"] }`}, "embed.origins"},
		{"origin other site", map[string]string{"embed": `{ origins: ["https://evil.com"] }`}, "embed.origins"},
		{"origin suffix trick", map[string]string{"embed": `{ origins: ["https://evilbnei.dev"] }`}, "embed.origins"},
		{"origin userinfo", map[string]string{"embed": `{ origins: ["https://u@opus.bnei.dev"] }`}, "embed.origins"},
		{"origin duplicate", map[string]string{"embed": `{ origins: ["https://opus.bnei.dev", "https://opus.bnei.dev"] }`}, "duplicate"},
		{"origin ok", map[string]string{"embed": `{ origins: ["https://opus.bnei.dev"] }`}, ""},
		{"origin port ok", map[string]string{"embed": `{ origins: ["https://opus.bnei.dev:8443"] }`}, ""},
		// credentials
		{"vault not name", map[string]string{"credentials": "{ vault: other, services: [{ host: api.anthropic.com, secret: A }] }"}, "credentials.vault"},
		{"no services", map[string]string{"credentials": "{ vault: valid-child, services: [] }"}, "credentials.services"},
		{"wildcard host", map[string]string{"credentials": `{ vault: valid-child, services: [{ host: "*.github.com", paths: ["/o/r/*"], secret: A }] }`}, "host"},
		{"unknown host", map[string]string{"credentials": `{ vault: valid-child, services: [{ host: gitlab.com, paths: ["/o/r/*"], secret: A }] }`}, "gitlab.com"},
		// The forge is named, never its host: a literal host is an unknown one, on either forge.
		{"literal github host", map[string]string{"git": push, "credentials": `{ vault: valid-child, services: [{ host: github.com, paths: ["/o/r/*"], secret: GH_VALID_CHILD }, { host: api.anthropic.com, secret: B }] }`}, `host "github.com" is not in`},
		{"literal forgejo host", map[string]string{"git": push, "credentials": `{ vault: valid-child, services: [{ host: git.bnei.dev, paths: ["/o/r/*"], secret: GH_VALID_CHILD }, { host: api.anthropic.com, secret: B }] }`}, `host "git.bnei.dev" is not in`},
		{"duplicate host", map[string]string{"credentials": `{ vault: valid-child, services: [{ host: api.anthropic.com, secret: A }, { host: api.anthropic.com, secret: B }] }`}, "duplicate"},
		{"lowercase secret", map[string]string{"credentials": "{ vault: valid-child, services: [{ host: api.anthropic.com, secret: abc }] }"}, "secret"},
		{"anthropic with paths", map[string]string{"credentials": `{ vault: valid-child, services: [{ host: api.anthropic.com, paths: ["/v1/*"], secret: A }] }`}, "no paths"},
		{"github without paths", map[string]string{"credentials": "{ vault: valid-child, services: [{ host: forge, secret: A }] }"}, "at least one path"},
		{"credentials ok", map[string]string{"git": push, "credentials": `{ vault: valid-child, services: [{ host: forge, paths: ["/o/r/*", "/o/r.git/*"], secret: GH_VALID_CHILD }, { host: forge-api, paths: ["/repos/o/r/*"], secret: GH_VALID_CHILD }, { host: api.anthropic.com, secret: B }] }`}, ""},
		{"another vault's PAT", map[string]string{"git": push, "credentials": `{ vault: valid-child, services: [{ host: forge, paths: ["/o/r/*"], secret: GH_OTHER }, { host: api.anthropic.com, secret: B }] }`}, "must be GH_VALID_CHILD"},
		{"PAT to the model host", map[string]string{"credentials": "{ vault: valid-child, services: [{ host: api.anthropic.com, secret: GH_VALID_CHILD }] }"}, "GitHub credential"},
		// docs/adr/0065
		{"no credentials", map[string]string{"credentials": ""}, "credentials is required"},
		{"no anthropic", map[string]string{"git": push, "credentials": `{ vault: valid-child, services: [{ host: forge, paths: ["/o/r/*"], secret: A }] }`}, "api.anthropic.com service"},
		// gateway ids: the vault's anthropic service is needed only when a claude-* id may run
		{"gateway only without anthropic ok", map[string]string{"model": "{ default: zai-org-glm-5, allow: [zai-org-glm-5, kimi-k2-7-code] }", "git": none, "credentials": `{ vault: valid-child, services: [{ host: forge, paths: ["/o/r/*"], secret: GH_VALID_CHILD }] }`}, ""},
		{"gateway default claude allowed needs anthropic", map[string]string{"model": "{ default: zai-org-glm-5, allow: [zai-org-glm-5, claude-opus-5] }", "git": none, "credentials": `{ vault: valid-child, services: [{ host: forge, paths: ["/o/r/*"], secret: GH_VALID_CHILD }] }`}, "api.anthropic.com service"},
		{"gateway model unknown id", map[string]string{"model": "{ default: glm-9, allow: [glm-9] }"}, "glm-9"},
		{"agent token key", map[string]string{"credentials": "{ vault: valid-child, services: [{ host: api.anthropic.com, secret: AGENT_VAULT_TOKEN }] }"}, "provisioner's own"},
		{"provisioner key", map[string]string{"credentials": "{ vault: valid-child, services: [{ host: api.anthropic.com, secret: FLEET_VAULT_GIT_USERNAME }] }"}, "provisioner's own"},
		{"github app key", map[string]string{"credentials": "{ vault: valid-child, services: [{ host: api.anthropic.com, secret: GITHUB_APP_PRIVATE_KEY }] }"}, "provisioner's own"},
		{"github in pr mode", map[string]string{"credentials": `{ vault: valid-child, services: [{ host: forge, paths: ["/o/r/*"], secret: A }, { host: api.anthropic.com, secret: B }] }`}, "git.mode push"},
		{"api.github in pr mode", map[string]string{"credentials": `{ vault: valid-child, services: [{ host: forge-api, paths: ["/repos/o/r/*"], secret: A }, { host: api.anthropic.com, secret: B }] }`}, "git.mode push"},
		// docs/adr/0065 amendment 2026-12-08: a pr-mode pod may hold the read-only forge token, never a write one.
		{"readOnly in pr mode ok", map[string]string{"credentials": `{ vault: valid-child, readOnly: true, services: [{ host: forge, paths: ["/o/r.git/*"], secret: GH_VALID_CHILD }, { host: api.anthropic.com, secret: B }] }`}, ""},
		{"readOnly many repos ok", map[string]string{"credentials": `{ vault: valid-child, readOnly: true, services: [{ host: forge, paths: ["/o/r.git/*", "/o/x.git/*"], secret: GH_VALID_CHILD }, { host: forge-api, paths: ["/repos/o/r/actions/*", "/repos/o/x/statuses/*", "/repos/o/x/git/refs/*"], secret: GH_VALID_CHILD }, { host: api.anthropic.com, secret: B }] }`}, ""},
		{"readOnly refuses the bare repo glob", map[string]string{"credentials": `{ vault: valid-child, readOnly: true, services: [{ host: forge, paths: ["/o/r/*"], secret: GH_VALID_CHILD }, { host: api.anthropic.com, secret: B }] }`}, "credentials.services[forge].paths"},
		{"readOnly refuses the owner glob", map[string]string{"credentials": `{ vault: valid-child, readOnly: true, services: [{ host: forge, paths: ["/o/*"], secret: GH_VALID_CHILD }, { host: api.anthropic.com, secret: B }] }`}, "credentials.services[forge].paths"},
		{"readOnly refuses api repo glob", map[string]string{"credentials": `{ vault: valid-child, readOnly: true, services: [{ host: forge-api, paths: ["/repos/o/r/*"], secret: GH_VALID_CHILD }, { host: api.anthropic.com, secret: B }] }`}, "credentials.services[forge-api].paths"},
		{"readOnly refuses api pulls", map[string]string{"credentials": `{ vault: valid-child, readOnly: true, services: [{ host: forge-api, paths: ["/repos/o/r/pulls/*"], secret: GH_VALID_CHILD }, { host: api.anthropic.com, secret: B }] }`}, "credentials.services[forge-api].paths"},
		{"readOnly refuses api issues", map[string]string{"credentials": `{ vault: valid-child, readOnly: true, services: [{ host: forge-api, paths: ["/repos/o/r/issues/*"], secret: GH_VALID_CHILD }, { host: api.anthropic.com, secret: B }] }`}, "credentials.services[forge-api].paths"},
		{"readOnly refuses issue comments", map[string]string{"credentials": `{ vault: valid-child, readOnly: true, services: [{ host: forge-api, paths: ["/repos/o/r/issues/comments/*"], secret: GH_VALID_CHILD }, { host: api.anthropic.com, secret: B }] }`}, "credentials.services[forge-api].paths"},
		{"readOnly refuses a mid-path glob", map[string]string{"credentials": `{ vault: valid-child, readOnly: true, services: [{ host: forge-api, paths: ["/repos/o/*/actions/*"], secret: GH_VALID_CHILD }, { host: api.anthropic.com, secret: B }] }`}, "credentials.services[forge-api].paths"},
		{"owner-wide path without readOnly", map[string]string{"git": push, "credentials": `{ vault: valid-child, services: [{ host: forge, paths: ["/o/r/*", "/o/*"], secret: GH_VALID_CHILD }, { host: api.anthropic.com, secret: B }] }`}, "credentials.services[forge].paths"},
		{"narrow api path without readOnly", map[string]string{"git": push, "credentials": `{ vault: valid-child, services: [{ host: forge, paths: ["/o/r/*"], secret: GH_VALID_CHILD }, { host: forge-api, paths: ["/repos/o/r/actions/*"], secret: GH_VALID_CHILD }, { host: api.anthropic.com, secret: B }] }`}, "credentials.services[forge-api].paths"},
		{"readOnly with push", map[string]string{"git": push, "credentials": `{ vault: valid-child, readOnly: true, services: [{ host: forge, paths: ["/o/r.git/*"], secret: GH_VALID_CHILD }, { host: api.anthropic.com, secret: B }] }`}, "cannot be set with git.mode push"},
		{"push without github", map[string]string{"git": push}, "git.mode push needs a forge"},
		// A read-only reviewer: GitHub credentials, but the vault mints read scopes.
		{"github in none mode", map[string]string{"git": none, "credentials": `{ vault: valid-child, services: [{ host: forge, paths: ["/o/r/*"], secret: GH_VALID_CHILD }, { host: api.anthropic.com, secret: B }] }`}, ""},
		{"none without github ok", map[string]string{"git": none}, ""},
		{"two repos", map[string]string{"git": push, "credentials": `{ vault: valid-child, services: [{ host: forge, paths: ["/o/r/*", "/o/x.git/*"], secret: A }, { host: api.anthropic.com, secret: B }] }`}, "one <owner>/<repo>"},
		{"two repos-owners", map[string]string{"git": push, "credentials": `{ vault: valid-child, services: [{ host: forge, paths: ["/reposx/y/*", "/reposz/y/*"], secret: A }, { host: api.anthropic.com, secret: B }] }`}, "one <owner>/<repo>"},
		{"api on another repo", map[string]string{"git": push, "credentials": `{ vault: valid-child, services: [{ host: forge, paths: ["/o/r/*"], secret: A }, { host: forge-api, paths: ["/repos/o/x/*"], secret: A }, { host: api.anthropic.com, secret: B }] }`}, "one <owner>/<repo>"},
		// owns / subscribes: shape only
		{"owns empty string", map[string]string{"owns": `{ repos: [""] }`}, "owns.repos"},
		{"owns duplicate", map[string]string{"owns": "{ repos: [a, a] }"}, "owns.repos"},
		{"owns non-string", map[string]string{"owns": "{ repos: [{ a: b }] }"}, "cannot unmarshal"},
		{"subscribes glob ok", map[string]string{"subscribes": `{ types: [dev.bnei.github.pull_request], subjects: ["github/opus-tech-hq/*", "x?"] }`}, ""},
		{"subscribes bad glob", map[string]string{"subscribes": `{ subjects: ["github/[ab]"] }`}, "subscribes.subjects"},
		{"subscribes type glob", map[string]string{"subscribes": `{ types: ["github.*"] }`}, "subscribes.types"},
		{"subscribes duplicate", map[string]string{"subscribes": "{ types: [a, a] }"}, "subscribes.types"},
		// human-facing events (infra-bootstrap ADR-0066 §4, docs/adr/0078 §4)
		{"subscribes no types", map[string]string{"subscribes": `{ subjects: ["github/x/*"] }`}, "subscribes.types must not be empty"},
		{"subscribes session type", map[string]string{"subscribes": `{ types: [dev.bnei.fleet.session.waiting] }`}, "human-facing types"},
		{"subscribes game type", map[string]string{"subscribes": `{ types: [dev.bnei.game.] }`}, "human-facing types"},
		{"subscribes too wide a type", map[string]string{"subscribes": `{ types: [dev.bnei.] }`}, "human-facing types"},
		{"subscribes fleet subject", map[string]string{"subscribes": `{ types: [dev.bnei.github.], subjects: ["fleet/*"] }`}, "human-facing subjects"},
		{"subscribes match-all subject ok", map[string]string{"subscribes": `{ types: [dev.bnei.github.], subjects: ["*"] }`}, ""},
		{"subscribes subject aimed at game", map[string]string{"subscribes": `{ types: [dev.bnei.github.], subjects: ["g*"] }`}, "human-facing subjects"},
		{"owns game type", map[string]string{"owns": `{ types: [dev.bnei.game.needs_you.] }`}, "owns.types"},
		{"owns fleet subject", map[string]string{"owns": `{ subjects: ["fleet/client/game/*"] }`}, "owns.subjects"},
		{"owns repos without types ok", map[string]string{"owns": `{ repos: [x] }`}, ""},
		// resources / limits / misc
		{"cpu over ceiling", map[string]string{"resources": `{ cpu: "8", memory: 1Gi }`}, "resources.cpu"},
		{"memory over ceiling", map[string]string{"resources": "{ cpu: 500m, memory: 8Gi }"}, "resources.memory"},
		{"memory one Mi over the 4Gi max", map[string]string{"resources": "{ cpu: 500m, memory: 4097Mi }"}, "resources.memory"},
		{"resources ok", map[string]string{"resources": "{ cpu: 4000m, memory: 4096Mi }"}, ""},
		{"bad timeout", map[string]string{"limits": "{ maxTurns: 10, timeout: forever, concurrency: 1, startupBudget: 3m }"}, "limits.timeout"},
		{"timeout too long", map[string]string{"limits": "{ maxTurns: 10, timeout: 13h, concurrency: 1, startupBudget: 3m }"}, "limits.timeout"},
		{"startup too long", map[string]string{"limits": "{ maxTurns: 10, timeout: 1h, concurrency: 1, startupBudget: 16m }"}, "limits.startupBudget"},
		{"zero concurrency", map[string]string{"limits": "{ maxTurns: 10, timeout: 1h, concurrency: 0, startupBudget: 3m }"}, "limits.concurrency"},
		{"answerTimeout ok", map[string]string{"limits": "{ maxTurns: 10, timeout: 1h, concurrency: 1, startupBudget: 3m, answerTimeout: 24h }"}, ""},
		{"answerTimeout bad", map[string]string{"limits": "{ maxTurns: 10, timeout: 1h, concurrency: 1, startupBudget: 3m, answerTimeout: soon }"}, "limits.answerTimeout"},
		{"answerTimeout zero", map[string]string{"limits": "{ maxTurns: 10, timeout: 1h, concurrency: 1, startupBudget: 3m, answerTimeout: 0s }"}, "limits.answerTimeout"},
		{"answerTimeout past retention", map[string]string{"limits": "{ maxTurns: 10, timeout: 1h, concurrency: 1, startupBudget: 3m, answerTimeout: 121h }"}, "limits.answerTimeout"},
		{"maxTurns too high", map[string]string{"limits": "{ maxTurns: 501, timeout: 1h, concurrency: 1, startupBudget: 3m }"}, "limits.maxTurns"},
		{"bad skill", map[string]string{"skills": "[Bad_Skill]"}, "skills"},
		// docs/adr/0070 §2, release two: interaction is gone from the spec.
		{"interaction key unknown", map[string]string{"interaction": "{ allow: [ask] }"}, "field interaction not found"},
		{"lifecycle outside ceiling", map[string]string{"lifecycle": "{ allow: [forever] }"}, "lifecycle"},
		{"agents key unknown", map[string]string{"agents": "[x]"}, "field agents not found"},
		{"output key unknown", map[string]string{"output": "{ x: y }"}, "field x not found"},
		// NUL: Postgres text/jsonb cannot store it, so it must be an invalid
		// row, not a failed sync transaction.
		{"NUL in a value", map[string]string{"systemPrompt": `{ append: "x\0y" }`}, "NUL"},
		{"NUL in a deny entry", map[string]string{"tools": `{ allow: [Read], deny: ["Edit(\x00)"] }`}, "NUL"},
		{"NUL in a key", map[string]string{"git": `{ mode: pr, identity: { name: a, email: a@b.c, "\u0000": 1 } }`}, "NUL"},
		{"NUL echoed by a type error", map[string]string{"limits": `{ maxTurns: "\0", timeout: 1h, concurrency: 1, startupBudget: 3m }`}, "NUL"},
		{"nested unknown key", map[string]string{"git": "{ mode: pr, identity: { name: a, email: a@b.c, foo: 1 } }"}, "field foo not found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, fileErrs := load(t, map[string]string{
				"definitions/base.yaml":        baseYAML,
				"definitions/valid-child.yaml": childYAML("valid-child", tc.kv),
			})
			if len(fileErrs) != 0 {
				t.Fatalf("file errors: %v", fileErrs)
			}
			r := got["valid-child"]
			msg := errText(r.Err)
			if tc.want == "" {
				if r.Err != nil || r.Effective == nil {
					t.Fatalf("want valid, got %v", r.Err)
				}
				return
			}
			if !strings.Contains(msg, tc.want) {
				t.Fatalf("want error containing %q, got %q", tc.want, msg)
			}
			if r.Effective != nil {
				t.Fatal("an invalid definition must have no Effective spec")
			}
		})
	}
}

func TestLoad_ExtendsTopLevelReplace(t *testing.T) {
	got, _ := load(t, map[string]string{
		"definitions/base.yaml": baseYAML,
		"definitions/cee.yaml": childYAML("cee", map[string]string{
			"tools": "{ allow: [Read, Grep] }",
			"mode":  "{ default: plan, allow: [plan] }",
		}),
	})
	r := got["cee"]
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if len(r.Effective.Tools.Deny) != 0 {
		t.Fatalf("child tools must replace the parent's whole tools, deny included: %v", r.Effective.Tools.Deny)
	}
	if got := r.Effective.Mode.Allow; len(got) != 1 || got[0] != "plan" {
		t.Fatalf("child mode must replace the parent's: %v", got)
	}
	if r.Abstract || r.Effective.Abstract {
		t.Fatal("abstract must not be inherited")
	}
	if r.Effective.Limits == nil || r.Effective.Limits.MaxTurns != 10 {
		t.Fatal("untouched keys are inherited")
	}
	if !got["base"].Abstract {
		t.Fatal("base is abstract")
	}
	if string(r.Own) == "" || strings.Contains(string(r.Own), "maxTurns") {
		t.Fatalf("Own is the file's own spec, not the merged one: %s", r.Own)
	}
}

func TestLoad_ExtendsErrors(t *testing.T) {
	t.Run("unknown parent", func(t *testing.T) {
		got, _ := load(t, map[string]string{"definitions/cee.yaml": childYAML("cee", map[string]string{"extends": "nope"})})
		if !strings.Contains(errText(got["cee"].Err), `extends unknown definition "nope"`) {
			t.Fatal(got["cee"].Err)
		}
	})
	t.Run("self cycle", func(t *testing.T) {
		got, _ := load(t, map[string]string{"definitions/cee.yaml": childYAML("cee", map[string]string{"extends": "cee"})})
		if !strings.Contains(errText(got["cee"].Err), "extends cycle: cee → cee") {
			t.Fatal(got["cee"].Err)
		}
	})
	t.Run("three cycle", func(t *testing.T) {
		got, _ := load(t, map[string]string{
			"definitions/a.yaml":   childYAML("a", map[string]string{"extends": "b"}),
			"definitions/b.yaml":   childYAML("b", map[string]string{"extends": "cee"}),
			"definitions/cee.yaml": childYAML("cee", map[string]string{"extends": "a"}),
			"definitions/d.yaml":   childYAML("d", map[string]string{"extends": "a"}),
		})
		for _, n := range []string{"a", "b", "cee"} {
			if !strings.Contains(errText(got[n].Err), "extends cycle") {
				t.Fatalf("%s: %v", n, got[n].Err)
			}
		}
		// d is not in the cycle, only extends a member: blamed as the parent's error.
		if e := errText(got["d"].Err); !strings.HasPrefix(e, `parent "a": `) || !strings.Contains(e, "extends cycle") {
			t.Fatalf("d: %v", e)
		}
	})
	t.Run("parent error propagates", func(t *testing.T) {
		bad := strings.Replace(baseYAML, "allow: [default, plan]", "allow: [default, bypassPermissions]", 1)
		got, fileErrs := load(t, map[string]string{
			"definitions/base.yaml": bad,
			"definitions/cee.yaml":  childYAML("cee", nil),
		})
		if !strings.Contains(errText(got["cee"].Err), `parent "base"`) {
			t.Fatal(got["cee"].Err)
		}
		if len(fileErrs) != 1 || !strings.Contains(fileErrs[0].Error(), "definitions/base.yaml") {
			t.Fatalf("an abstract definition's error has no row, so it must be a file error: %v", fileErrs)
		}
	})
	t.Run("abstract without required fields is fine", func(t *testing.T) {
		got, fileErrs := load(t, map[string]string{"definitions/base.yaml": baseYAML})
		if got["base"].Err != nil || len(fileErrs) != 0 {
			t.Fatal(got["base"].Err, fileErrs)
		}
	})
}

func TestLoad_FileStrictness(t *testing.T) {
	valid := childYAML("cee", nil)
	cases := []struct {
		name, path, body, want string
	}{
		{"unknown top-level key", "definitions/cee.yaml", valid + "extra: 1\n", "field extra not found"},
		{"unknown spec key", "definitions/cee.yaml", strings.Replace(valid, "spec:\n", "spec:\n  colour: red\n", 1), "field colour not found"},
		{"two documents", "definitions/cee.yaml", valid + "---\n" + valid, "one YAML document"},
		{"wrong apiVersion", "definitions/cee.yaml", strings.Replace(valid, "v1alpha1", "v1", 1), "apiVersion"},
		{"wrong kind", "definitions/cee.yaml", strings.Replace(valid, "AgentDefinition", "AgentClient", 1), "kind"},
		{"name not stem", "definitions/d.yaml", valid, `metadata.name "cee" must equal the file stem "d"`},
		{"bad name", "definitions/C_1.yaml", strings.Replace(valid, "name: c }", "name: C_1 }", 1), "metadata.name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"definitions/base.yaml": baseYAML, tc.path: tc.body}
			got, fileErrs := load(t, files)
			var msgs []string
			for _, r := range got {
				msgs = append(msgs, errText(r.Err))
			}
			for _, e := range fileErrs {
				msgs = append(msgs, e.Error())
			}
			if !strings.Contains(strings.Join(msgs, "\n"), tc.want) {
				t.Fatalf("want %q in %q", tc.want, msgs)
			}
		})
	}
}

func TestLoad_Paths(t *testing.T) {
	_, fileErrs := load(t, map[string]string{
		"definitions/README.md":         "docs are ignored",
		"definitions/clients/README.md": "so are these",
		"definitions/typo.yml":          "x",
		"definitions/nested/x.yaml":     "x",
		"definitions/\xff.yaml":         "x", // git allows it; a TEXT name column does not
	})
	if len(fileErrs) != 3 {
		t.Fatalf("want 3 path errors (.yml, nested, not UTF-8), got %v", fileErrs)
	}
}

const clientYAML = `apiVersion: fleet.bnei.dev/v1alpha1
kind: AgentClient
metadata: { name: bridge }
spec:
  tokenRef: FLEET_CLIENT_TOKEN_BRIDGE
  actors: { allow: [MohammadBnei] }
  definitions: [%s]
`

func clientWith(defs, tokenRef, actors string) string {
	s := strings.Replace(clientYAML, "%s", defs, 1)
	if tokenRef != "" {
		s = strings.Replace(s, "FLEET_CLIENT_TOKEN_BRIDGE", tokenRef, 1)
	}
	if actors != "" {
		s = strings.Replace(s, "[MohammadBnei]", actors, 1)
	}
	return s
}

func TestLoad_Clients(t *testing.T) {
	invoked := childYAML("cee", map[string]string{"invokers": "[bridge]"})
	cases := []struct {
		name         string
		client, def  string
		wantFile     string // substring in fileErrs
		wantDefError string // substring in c's error
	}{
		{"agreement", clientWith("cee", "", ""), invoked, "", ""},
		{"empty stub", clientWith("", "", ""), childYAML("cee", nil), "", ""},
		{"invoker missing", clientWith("cee", "", ""), childYAML("cee", nil), `does not list client "bridge" in invokers`, ""},
		{"client does not list it back", clientWith("", "", ""), invoked, "", `client "bridge" does not list it`},
		{"unknown client", clientWith("", "", ""), childYAML("cee", map[string]string{"invokers": "[ci]"}), "", `unknown client "ci"`},
		{"unknown definition", clientWith("cee, ghost", "", ""), invoked, `unknown definition "ghost"`, ""},
		{"bad tokenRef", clientWith("cee", "secret-value", ""), invoked, "tokenRef", ""},
		{"empty actors", clientWith("cee", "", "[]"), invoked, "actors.allow", ""},
		{"bad actor", clientWith("cee", "", "[not a login]"), invoked, "actors.allow", ""},
		{"agent actor", clientWith("cee", "", "[moha, agent:agent-reviewer-x]"), invoked, "", ""},
		{"agent actor bad name", clientWith("cee", "", "[agent:Bad_Name]"), invoked, "actors.allow", ""},
		{"agent actor empty name", clientWith("cee", "", "[\"agent:\"]"), invoked, "actors.allow", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, fileErrs := load(t, map[string]string{
				"definitions/base.yaml":           baseYAML,
				"definitions/cee.yaml":            tc.def,
				"definitions/clients/bridge.yaml": tc.client,
			})
			var fe []string
			for _, e := range fileErrs {
				fe = append(fe, e.Error())
			}
			joined := strings.Join(fe, "\n")
			if tc.wantFile == "" && joined != "" {
				t.Fatalf("unexpected file errors: %s", joined)
			}
			if !strings.Contains(joined, tc.wantFile) {
				t.Fatalf("want %q in file errors %q", tc.wantFile, joined)
			}
			msg := errText(got["cee"].Err)
			if tc.wantDefError == "" && msg != "" {
				t.Fatalf("unexpected definition error: %s", msg)
			}
			if !strings.Contains(msg, tc.wantDefError) {
				t.Fatalf("want %q in %q", tc.wantDefError, msg)
			}
		})
	}
}

// validate is what the registry re-runs on stored rows; it must reject what
// Load rejects even when handed a Spec directly.
func TestValidate_RejectsBypassOnAStoredSpec(t *testing.T) {
	got, _ := load(t, map[string]string{"definitions/base.yaml": baseYAML, "definitions/cee.yaml": childYAML("cee", nil)})
	s := *got["cee"].Effective
	s.Mode = &Mode{Default: "bypassPermissions", Allow: []string{"bypassPermissions"}}
	if err := validate("cee", &s); err == nil || !strings.Contains(err.Error(), "skips canUseTool") {
		t.Fatalf("want bypassPermissions rejected, got %v", err)
	}
	s.Mode = &Mode{Default: "auto", Allow: []string{"auto"}}
	if err := validate("cee", &s); err != nil {
		t.Fatalf("auto is in the ceiling (docs/adr/0076): %v", err)
	}
}

func TestValidServicePathReadOnly(t *testing.T) {
	ok := map[string][]string{ForgeGit: {"/o/r.git/*"}, ForgeAPI: {"/repos/o/r/actions/*", "/repos/o/r/statuses/*", "/repos/o/r/git/refs/*"}}
	bad := map[string][]string{
		ForgeGit: {"/o/r/*", "/o/*", "/o/r.git", "/o/../r.git/*"},
		ForgeAPI: {"/repos/o/r/*", "/repos/o/*", "/repos/o/r/pulls/*", "/repos/o/r/issues/*", "/repos/o/r/issues/comments/*", "/repos/o/r/commits/*",
			"/repos/o/*/actions/*", "/repos/o/r/actions/runs/*", "/repos/o/r/git/*", "/repos/o/r/actions"},
	}
	for host, ps := range ok {
		for _, p := range ps {
			if !validServicePath(host, p, true) {
				t.Errorf("%s %s: want accepted read-only", host, p)
			}
		}
	}
	for host, ps := range bad {
		for _, p := range ps {
			if validServicePath(host, p, true) {
				t.Errorf("%s %s: want rejected read-only", host, p)
			}
		}
	}
}

func TestValidServicePath(t *testing.T) {
	ok := map[string][]string{
		ForgeGit: {"/o/r/*", "/o/r.git/*", "/opus-tech-hq/workspace.git/*"},
		ForgeAPI: {"/repos/o/r/*"},
	}
	bad := map[string][]string{
		ForgeGit: {"/o/*", "/o/r", "/o/r/**", "/o/*/r/*", "/o/../r/*", "/../r/*", "/o/r%2F/*", "/o/r/x/*", "o/r/*", "/o/r/*x"},
		ForgeAPI: {"/repos/o/*", "/o/r/*", "/repos/o/r/x/*", "/repos/../r/*"},
	}
	for host, ps := range ok {
		for _, p := range ps {
			if !validServicePath(host, p, false) {
				t.Errorf("%s %s: want accepted", host, p)
			}
		}
	}
	for host, ps := range bad {
		for _, p := range ps {
			if validServicePath(host, p, false) {
				t.Errorf("%s %s: want rejected", host, p)
			}
		}
	}
}

// A non-abstract spec with no tool or lifecycle bound has no
// bound at all (nil tools = the SDK's default tool set), so absence fails.
func TestLoad_RequiresBounds(t *testing.T) {
	bare := strings.NewReplacer(
		"  tools: { allow: [Read], deny: [\"Edit(.git/**)\"] }\n", "",
		"  lifecycle: { allow: [resident] }\n", "",
	).Replace(baseYAML)
	got, fileErrs := load(t, map[string]string{"definitions/base.yaml": bare, "definitions/cee.yaml": childYAML("cee", nil)})
	if len(fileErrs) != 0 {
		t.Fatalf("an abstract base may leave them out: %v", fileErrs)
	}
	msg := errText(got["cee"].Err)
	for _, want := range []string{"tools is required", "lifecycle is required"} {
		if !strings.Contains(msg, want) {
			t.Errorf("want %q in %q", want, msg)
		}
	}
}

// docs/adr/0077: model is optional. Absent everywhere, the definition is
// valid and its effective spec carries no model.
func TestLoad_ModelOptional(t *testing.T) {
	noModel := strings.Replace(baseYAML, "  model: { default: claude-opus-5, allow: [claude-opus-5] }\n", "", 1)
	if noModel == baseYAML {
		t.Fatal("fixture did not change")
	}
	got, fileErrs := load(t, map[string]string{"definitions/base.yaml": noModel, "definitions/cee.yaml": childYAML("cee", nil)})
	if len(fileErrs) != 0 {
		t.Fatalf("file errors: %v", fileErrs)
	}
	if r := got["cee"]; r.Err != nil || r.Effective == nil || r.Effective.Model != nil {
		t.Fatalf("want valid with no model, got err %v effective %+v", r.Err, r.Effective)
	}
}

// The KEY-name checks exist to catch a pasted secret, so they never echo it.
func TestLoad_SecretValuesNeverEchoed(t *testing.T) {
	const leaked = "ghp_PASTEDtokenVALUE123"
	got, fileErrs := load(t, map[string]string{
		"definitions/base.yaml": baseYAML,
		"definitions/cee.yaml": childYAML("cee", map[string]string{
			"credentials": "{ vault: cee, services: [{ host: api.anthropic.com, secret: " + leaked + " }] }",
		}),
		"definitions/clients/bridge.yaml": clientWith("", leaked, ""),
	})
	all := errText(got["cee"].Err)
	for _, e := range fileErrs {
		all += "\n" + e.Error()
	}
	if !strings.Contains(all, "tokenRef") || !strings.Contains(all, "credentials.services") {
		t.Fatalf("want both KEY-name errors, got %q", all)
	}
	if strings.Contains(all, leaked) {
		t.Fatalf("a secret value was echoed: %q", all)
	}
}

// docs/adr/0065, 0075: vault slug minimum and the executor's and owner
// vaults' reserved prefixes, which the provisioner's prune never empties.
func TestLoad_VaultNames(t *testing.T) {
	got, _ := load(t, map[string]string{
		"definitions/base.yaml":       baseYAML,
		"definitions/ab.yaml":         childYAML("ab", nil),
		"definitions/executor-x.yaml": childYAML("executor-x", nil),
		"definitions/owner-x.yaml":    childYAML("owner-x", nil),
	})
	if msg := errText(got["ab"].Err); !strings.Contains(msg, "at least 3") {
		t.Errorf("ab: %q", msg)
	}
	for _, n := range []string{"executor-x", "owner-x"} {
		if msg := errText(got[n].Err); !strings.Contains(msg, "reserved") {
			t.Errorf("%s: %q", n, msg)
		}
	}
}

func TestGitHubRepo(t *testing.T) {
	for _, tc := range []struct {
		c    *Credentials
		want string
	}{
		{nil, ""},
		{&Credentials{Services: []Service{{Host: "api.anthropic.com"}}}, ""},
		{&Credentials{Services: []Service{{Host: ForgeGit, Paths: []string{"/MohammadBnei/notes/*", "/MohammadBnei/notes.git/*"}}}}, "MohammadBnei/notes"},
		{&Credentials{Services: []Service{{Host: ForgeAPI, Paths: []string{"/repos/o/r/*"}}}}, "o/r"},
		{&Credentials{Services: []Service{{Host: ForgeGit, Paths: []string{"/reposlab/notes/*", "/reposlab/notes.git/*"}}}}, "reposlab/notes"},
	} {
		if got := GitHubRepo(tc.c); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.c, got, tc.want)
		}
	}
}

// docs/adr/0068 §4: a definition sharing an island definition's workspace
// repo must list embed.origins itself, or it would write scripts without the
// worker's ask.
func TestLoad_IslandWorkspaceIsNotShared(t *testing.T) {
	embed := `{ origins: ["https://notes.bnei.dev"] }`
	got, _ := load(t, map[string]string{
		"definitions/base.yaml":   baseYAML,
		"definitions/island.yaml": childYAML("island", map[string]string{"embed": embed}),
		"definitions/plain.yaml":  childYAML("plain", nil),
		"definitions/both.yaml":   childYAML("both", map[string]string{"embed": embed}),
		"definitions/other.yaml":  childYAML("other", map[string]string{"workspace": "{ kind: repo, repo: notes }"}),
	})
	if got["island"].Err != nil || got["both"].Err != nil || got["other"].Err != nil {
		t.Fatalf("island %v, both %v, other %v", got["island"].Err, got["both"].Err, got["other"].Err)
	}
	if err := got["plain"].Err; err == nil || !strings.Contains(err.Error(), "island host") || got["plain"].Effective != nil {
		t.Fatalf("plain shares the island's repo without embed: %v", err)
	}
}

// docs/adr/0066 §3: a tokenRef is a FLEET_CLIENT_TOKEN_* name, owned by one
// client; none is an in-process client.
func TestLoad_ClientTokenRefs(t *testing.T) {
	other := strings.ReplaceAll(clientWith("", "", ""), "name: bridge", "name: other")
	_, valid, fileErrs := LoadAll(map[string][]byte{
		"definitions/base.yaml":           []byte(baseYAML),
		"definitions/clients/bridge.yaml": []byte(clientWith("", "", "")),
		"definitions/clients/other.yaml":  []byte(other),
	})
	if len(valid) != 1 || len(fileErrs) != 1 || !strings.Contains(fileErrs[0].Error(), "already client") {
		t.Fatalf("shared tokenRef: valid %v, errs %v", valid, fileErrs)
	}
	_, _, fileErrs = LoadAll(map[string][]byte{
		"definitions/base.yaml":           []byte(baseYAML),
		"definitions/clients/bridge.yaml": []byte(clientWith("", "AGENTFLEET_DB_PASSWORD", "")),
	})
	if len(fileErrs) != 1 || !strings.Contains(fileErrs[0].Error(), "FLEET_CLIENT_TOKEN_") {
		t.Fatalf("tokenRef outside the prefix: %v", fileErrs)
	}
	announce := strings.Replace(clientWith("", "", ""), "  tokenRef: FLEET_CLIENT_TOKEN_BRIDGE\n", "  tokenRef: FLEET_CLIENT_TOKEN_BRIDGE\n  announceSessions: true\n", 1)
	if _, valid, fileErrs = LoadAll(map[string][]byte{"definitions/base.yaml": []byte(baseYAML), "definitions/clients/bridge.yaml": []byte(announce)}); len(fileErrs) != 0 || len(valid) != 1 || !valid[0].Spec.AnnounceSessions {
		t.Fatalf("announceSessions: %v %v", valid, fileErrs)
	}
	noRef := strings.Replace(clientWith("", "", ""), "  tokenRef: FLEET_CLIENT_TOKEN_BRIDGE\n", "", 1)
	_, valid, fileErrs = LoadAll(map[string][]byte{"definitions/base.yaml": []byte(baseYAML), "definitions/clients/bridge.yaml": []byte(noRef)})
	if len(fileErrs) != 0 || len(valid) != 1 || valid[0].Spec.TokenRef != "" {
		t.Fatalf("in-process client: %v %v", valid, fileErrs)
	}
}

// docs/adr/0070 §1: maxParked is a positive int, 20 when unset.
func TestLoad_ClientMaxParked(t *testing.T) {
	for _, tc := range []struct {
		line string
		want int    // ParkedCap of the valid client
		err  string // substring in fileErrs
	}{
		{"", DefaultMaxParked, ""},
		{"  maxParked: 5\n", 5, ""},
		{"  maxParked: 0\n", 0, "maxParked must be a positive integer"},
		{"  maxParked: -3\n", 0, "maxParked must be a positive integer"},
		{"  maxParked: lots\n", 0, "cannot unmarshal"},
	} {
		y := strings.Replace(clientWith("", "", ""), "  tokenRef:", tc.line+"  tokenRef:", 1)
		_, valid, fileErrs := LoadAll(map[string][]byte{"definitions/base.yaml": []byte(baseYAML), "definitions/clients/bridge.yaml": []byte(y)})
		if tc.err != "" {
			if len(valid) != 0 || len(fileErrs) != 1 || !strings.Contains(fileErrs[0].Error(), tc.err) {
				t.Errorf("%q: valid %v, errs %v", tc.line, valid, fileErrs)
			}
			continue
		}
		if len(fileErrs) != 0 || len(valid) != 1 || valid[0].Spec.ParkedCap() != tc.want {
			t.Errorf("%q: valid %v, errs %v", tc.line, valid, fileErrs)
		}
	}
}

// docs/adr/0089 §2: answers is "none" or unset.
func TestLoad_ClientAnswers(t *testing.T) {
	for _, tc := range []struct{ line, want, err string }{
		{"", "", ""},
		{"  answers: none\n", AnswersNone, ""},
		{"  answers: all\n", "", `answers must be "none" or unset`},
	} {
		y := strings.Replace(clientWith("", "", ""), "  tokenRef:", tc.line+"  tokenRef:", 1)
		_, valid, fileErrs := LoadAll(map[string][]byte{"definitions/base.yaml": []byte(baseYAML), "definitions/clients/bridge.yaml": []byte(y)})
		if tc.err != "" {
			if len(valid) != 0 || len(fileErrs) != 1 || !strings.Contains(fileErrs[0].Error(), tc.err) {
				t.Errorf("%q: valid %v, errs %v", tc.line, valid, fileErrs)
			}
			continue
		}
		if len(fileErrs) != 0 || len(valid) != 1 || valid[0].Spec.Answers != tc.want {
			t.Errorf("%q: valid %v, errs %v", tc.line, valid, fileErrs)
		}
	}
}

// docs/adr/0070 §6 and owner answer 1: limits.maxParks is a positive int,
// DefaultMaxParks when unset, and absent from effective then, so a frozen
// row's JSON is unchanged.
func TestLoad_LimitsMaxParks(t *testing.T) {
	three := 3
	for _, tc := range []struct {
		extra string
		want  *int
		err   string
	}{
		{"", nil, ""},
		{", maxParks: 3", &three, ""},
		{", maxParks: 0", nil, "limits.maxParks 0 must be a positive integer"},
		{", maxParks: -1", nil, "limits.maxParks -1 must be a positive integer"},
		{", maxParks: lots", nil, "cannot unmarshal"},
	} {
		limits := "{ maxTurns: 10, timeout: 30m, concurrency: 1, startupBudget: 3m" + tc.extra + " }"
		got, _ := load(t, map[string]string{
			"definitions/base.yaml":  baseYAML,
			"definitions/parks.yaml": childYAML("parks", map[string]string{"limits": limits}),
		})
		r := got["parks"]
		if tc.err != "" {
			if !strings.Contains(errText(r.Err), tc.err) {
				t.Errorf("%q: err %v, want %q", tc.extra, r.Err, tc.err)
			}
			continue
		}
		if r.Err != nil || r.Effective == nil {
			t.Fatalf("%q: %v", tc.extra, r.Err)
		}
		if m := r.Effective.Limits.MaxParks; (m == nil) != (tc.want == nil) || (m != nil && *m != *tc.want) {
			t.Errorf("%q: maxParks %v, want %v", tc.extra, m, tc.want)
		}
		if b, _ := json.Marshal(r.Effective.Limits); tc.want == nil && strings.Contains(string(b), "maxParks") {
			t.Errorf("unset maxParks is in effective: %s", b)
		}
	}
}

// docs/adr/0086 §3: a first responder (trust.untrusted: B) is single-shot, typed, subscribed, and holds no GitHub write.
func TestLoad_FirstResponder(t *testing.T) {
	responder := func(over map[string]string) map[string]string {
		kv := map[string]string{
			"lifecycle":  "{ allow: [single-shot] }",
			"git":        "{ mode: none, identity: { name: a, email: a@b.c } }",
			"trust":      "{ untrusted: B, scale: { min: 1, max: 3 } }",
			"subscribes": "{ types: [dev.bnei.alert.] }",
			"output":     "{ schema: { type: object } }",
		}
		for k, v := range over {
			kv[k] = v
		}
		return kv
	}
	cases := []struct {
		name string
		kv   map[string]string
		want string
	}{
		{"valid", responder(nil), ""},
		{"C needs nothing more", map[string]string{"trust": "{ untrusted: C }"}, ""},
		{"a letter that is not B or C", responder(map[string]string{"trust": "{ untrusted: A }"}), "must be B or C"},
		{"resident too", responder(map[string]string{"lifecycle": "{ allow: [resident, single-shot] }"}), "exactly [single-shot]"},
		{"push mode", responder(map[string]string{"git": "{ mode: push, branch: main, identity: { name: a, email: a@b.c } }"}), "no GitHub write"},
		{"pr mode", responder(map[string]string{"git": "{ mode: pr, identity: { name: a, email: a@b.c } }"}), "no GitHub write"},
		{"no output schema", responder(map[string]string{"output": ""}), "output.schema is required"},
		{"no subscribes", responder(map[string]string{"subscribes": ""}), "subscribes is required"},
		{"subject filter", responder(map[string]string{"subscribes": "{ types: [dev.bnei.alert.], subjects: [\"alert/*\"] }"}), "subscribes.subjects"},
		{"scale inverted", responder(map[string]string{"trust": "{ untrusted: B, scale: { min: 3, max: 1 } }"}), "trust.scale"},
		{"scale too wide", responder(map[string]string{"trust": "{ untrusted: B, scale: { min: 1, max: 51 } }"}), "trust.scale"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := load(t, map[string]string{"definitions/base.yaml": baseYAML, "definitions/resp.yaml": childYAML("resp", tc.kv)})
			r := got["resp"]
			if tc.want == "" {
				if r.Err != nil {
					t.Fatalf("want valid: %v", r.Err)
				}
				if tc.kv["trust"] == "{ untrusted: C }" == r.Effective.Responder() {
					t.Fatalf("Responder() is true only for B: %+v", r.Effective.Trust)
				}
				return
			}
			if !strings.Contains(errText(r.Err), tc.want) {
				t.Fatalf("want error containing %q, got %q", tc.want, errText(r.Err))
			}
		})
	}
}

// docs/adr/0084 §2: a standing definition is the only lifecycle it has, takes no untrusted letter, and neither owns
// nor subscribes to an untrusted event type.
func TestLoad_Standing(t *testing.T) {
	cases := []struct {
		name string
		kv   map[string]string
		want string
	}{
		{"valid", map[string]string{"lifecycle": "{ allow: [standing] }"}, ""},
		{"valid with a fleet subscription", map[string]string{"lifecycle": "{ allow: [standing] }", "subscribes": "{ types: [dev.bnei.github.] }"}, ""},
		{"mixed with resident", map[string]string{"lifecycle": "{ allow: [standing, resident] }"}, "standing must be the only lifecycle"},
		{"untrusted letter", map[string]string{"lifecycle": "{ allow: [standing] }", "trust": "{ untrusted: C }"}, "trust.untrusted"},
		{"alert subscription", map[string]string{"lifecycle": "{ allow: [standing] }", "subscribes": "{ types: [dev.bnei.alert.] }"}, "untrusted types"},
		{"broad subscription reaches alerts", map[string]string{"lifecycle": "{ allow: [standing] }", "subscribes": "{ types: [dev.bnei.a] }"}, "untrusted types"},
		{"alert ownership", map[string]string{"lifecycle": "{ allow: [standing] }", "owns": "{ types: [dev.bnei.alert.firing] }"}, "untrusted types"},
		{"not standing keeps its alert subscription", map[string]string{"subscribes": "{ types: [dev.bnei.alert.] }"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := load(t, map[string]string{"definitions/base.yaml": baseYAML, "definitions/cee.yaml": childYAML("cee", tc.kv)})
			err := got["cee"].Err
			if tc.want == "" && err != nil {
				t.Fatalf("want valid: %v", err)
			}
			if tc.want != "" && !strings.Contains(errText(err), tc.want) {
				t.Fatalf("want error containing %q, got %q", tc.want, errText(err))
			}
		})
	}
}

// docs/adr/0084 §2: the standing: prefix is a character's principal, never a client's.
func TestLoad_StandingPrefixReservedInClientFiles(t *testing.T) {
	_, errs := load(t, map[string]string{
		"definitions/clients/standing:ops.yaml": "apiVersion: fleet.bnei.dev/v1alpha1\nkind: AgentClient\nmetadata: { name: \"standing:ops\" }\nspec:\n  actors: { allow: [MohammadBnei] }\n",
	})
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "reserved for standing characters") {
		t.Fatalf("want the reserved-prefix error, got %v", errs)
	}
}

// docs/adr/0084 §6: a character's reach. spawns.allow names valid single-shot definitions, and each reach tool
// needs what it acts on.
func TestLoad_Reach(t *testing.T) {
	standing := func(kv map[string]string) map[string]string {
		m := map[string]string{"lifecycle": "{ allow: [standing] }"}
		for k, v := range kv {
			m[k] = v
		}
		return m
	}
	shot := map[string]string{"lifecycle": "{ allow: [single-shot] }"}
	responder := func(kv map[string]string) map[string]string {
		m := map[string]string{"lifecycle": "{ allow: [single-shot] }", "trust": "{ untrusted: B }", "git": "{ mode: none, identity: { name: a, email: a@b.c } }",
			"output": "{ schema: { type: object } }", "subscribes": "{ types: [dev.bnei.alert.] }"}
		for k, v := range kv {
			m[k] = v
		}
		return m
	}
	cases := []struct {
		name string
		kv   map[string]string
		want string
	}{
		{"spawn", standing(map[string]string{"spawns": "{ allow: [worker] }", "sidecarTools": "[AskUserQuestion, spawn_worker, wait_for_result]", "limits": "{ maxTurns: 10, timeout: 30m, concurrency: 1, startupBudget: 3m, spawns: { concurrent: 2, perHour: 4, perDay: 10 } }"}), ""},
		{"spawns on a worker", map[string]string{"spawns": "{ allow: [worker] }"}, "only a standing definition may spawn"},
		{"empty allow", standing(map[string]string{"spawns": "{ allow: [] }"}), "spawns.allow must not be empty"},
		{"self", standing(map[string]string{"spawns": "{ allow: [cee] }"}), "the spawner itself"},
		{"unknown", standing(map[string]string{"spawns": "{ allow: [nope] }"}), "not a valid definition"},
		{"resident target", standing(map[string]string{"spawns": "{ allow: [resi] }"}), "must be single-shot only"},
		{"responder target", standing(map[string]string{"spawns": "{ allow: [alertresp] }"}), "is a first responder"},
		{"standing target", standing(map[string]string{"spawns": "{ allow: [other] }"}), "must be single-shot only"},
		{"spawn_worker needs spawns", standing(map[string]string{"sidecarTools": "[AskUserQuestion, spawn_worker]"}), "spawn_worker needs spawns.allow"},
		{"wait needs spawn", standing(map[string]string{"spawns": "{ allow: [worker] }", "sidecarTools": "[AskUserQuestion, wait_for_result]"}), "wait_for_result needs spawn_worker"},
		{"reach tool on a worker", map[string]string{"sidecarTools": "[AskUserQuestion, list_responder_cards]"}, "standing character's tool"},
		{"open_issue needs repos", standing(map[string]string{"sidecarTools": "[AskUserQuestion, open_issue]"}), "open_issue needs owns.repos"},
		{"open_issue", standing(map[string]string{"sidecarTools": "[AskUserQuestion, open_issue]", "owns": "{ repos: [a/b] }"}), ""},
		{"view_logs needs namespaces", standing(map[string]string{"sidecarTools": "[AskUserQuestion, view_logs]"}), "view_logs needs cluster.logNamespaces"},
		{"view_logs", standing(map[string]string{"sidecarTools": "[AskUserQuestion, view_logs]", "cluster": "{ logNamespaces: [agent-fleet] }"}), ""},
		{"kubectl_read needs cluster.read", standing(map[string]string{"sidecarTools": "[AskUserQuestion, kubectl_read]"}), "kubectl_read needs cluster.read"},
		{"kubectl_read", standing(map[string]string{"sidecarTools": "[AskUserQuestion, kubectl_read]", "cluster": "{ read: true }"}), ""},
		{"query_metrics", standing(map[string]string{"sidecarTools": "[AskUserQuestion, query_metrics]"}), ""},
		{"query_metrics on a worker", map[string]string{"sidecarTools": "[AskUserQuestion, query_metrics]"}, "first responder's tool"},
		{"responder reads", responder(map[string]string{"sidecarTools": "[AskUserQuestion, kubectl_read, view_logs, query_metrics]", "cluster": "{ read: true, logNamespaces: [agent-fleet] }"}), ""},
		{"responder view_logs needs namespaces", responder(map[string]string{"sidecarTools": "[AskUserQuestion, view_logs]"}), "view_logs needs cluster.logNamespaces"},
		{"responder spawn_worker", responder(map[string]string{"sidecarTools": "[AskUserQuestion, spawn_worker]", "spawns": "{ allow: [worker] }"}), "standing character's tool"},
		{"responder open_issue", responder(map[string]string{"sidecarTools": "[AskUserQuestion, open_issue]", "owns": "{ repos: [a/b] }"}), "standing character's tool"},
		{"view_logs on a worker", map[string]string{"sidecarTools": "[AskUserQuestion, view_logs]", "cluster": "{ logNamespaces: [agent-fleet] }"}, "first responder's tool"},
		{"run_code on a worker", map[string]string{"sidecarTools": "[AskUserQuestion, run_code]"}, ""},
		{"run_code with its inner reads", responder(map[string]string{"sidecarTools": "[AskUserQuestion, run_code, view_logs]", "cluster": "{ logNamespaces: [agent-fleet] }"}), ""},
		{"speak", standing(map[string]string{"sidecarTools": "[AskUserQuestion, speak]"}), ""},
		{"speak on a worker", map[string]string{"sidecarTools": "[AskUserQuestion, speak]"}, "standing character's tool"},
		{"responder reads a job", responder(map[string]string{"sidecarTools": "[AskUserQuestion, view_logs]", "cluster": "{ logJobs: [forgejo-actions] }"}), ""},
		{"bad job", responder(map[string]string{"sidecarTools": "[AskUserQuestion, view_logs]", "cluster": "{ logJobs: [\"A b\"] }"}), "not a plain job label"},
		{"jobs on a worker", map[string]string{"cluster": "{ logJobs: [forgejo-actions] }"}, "only a standing definition or a first responder"},
		{"bad namespace", standing(map[string]string{"cluster": "{ logNamespaces: [\"A b\"] }"}), "not a namespace name"},
		{"limits without spawns", standing(map[string]string{"limits": "{ maxTurns: 10, timeout: 30m, concurrency: 1, startupBudget: 3m, spawns: { concurrent: 1 } }"}), "limits.spawns needs spawns.allow"},
		{"limits too wide", standing(map[string]string{"spawns": "{ allow: [worker] }", "limits": "{ maxTurns: 10, timeout: 30m, concurrency: 1, startupBudget: 3m, spawns: { concurrent: 11 } }"}), "limits.spawns"},
		{"budget", standing(map[string]string{"limits": "{ maxTurns: 10, timeout: 30m, concurrency: 1, startupBudget: 3m, turnsPerDay: 50 }"}), ""},
		{"budget on a worker", map[string]string{"limits": "{ maxTurns: 10, timeout: 30m, concurrency: 1, startupBudget: 3m, turnsPerDay: 50 }"}, "only a standing definition has a daily turn budget"},
		{"budget too wide", standing(map[string]string{"limits": "{ maxTurns: 10, timeout: 30m, concurrency: 1, startupBudget: 3m, turnsPerDay: 10001 }"}), "limits.turnsPerDay"},
		{"budget negative", standing(map[string]string{"limits": "{ maxTurns: 10, timeout: 30m, concurrency: 1, startupBudget: 3m, turnsPerDay: -1 }"}), "limits.turnsPerDay"},
	}
	for _, c := range personaCases {
		cases = append(cases, struct {
			name string
			kv   map[string]string
			want string
		}{"persona " + c.name, standing(map[string]string{"persona": c.persona}), c.want})
	}
	cases = append(cases, struct {
		name string
		kv   map[string]string
		want string
	}{"persona on a worker", map[string]string{"persona": "{ display_name: A, home: world }"}, "only a standing definition is a character"})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := load(t, map[string]string{
				"definitions/base.yaml":   baseYAML,
				"definitions/worker.yaml": childYAML("worker", shot),
				"definitions/resi.yaml":   childYAML("resi", nil),
				"definitions/other.yaml":  childYAML("other", standing(nil)),
				"definitions/alertresp.yaml": childYAML("alertresp", map[string]string{
					"lifecycle": "{ allow: [single-shot] }", "trust": "{ untrusted: B }", "git": "{ mode: none, identity: { name: a, email: a@b.c } }",
					"output": "{ schema: { type: object } }", "subscribes": "{ types: [dev.bnei.alert.] }"}),
				"definitions/cee.yaml": childYAML("cee", tc.kv),
			})
			err := got["cee"].Err
			if tc.want == "" && err != nil {
				t.Fatalf("want valid: %v", err)
			}
			if tc.want != "" && !strings.Contains(errText(err), tc.want) {
				t.Fatalf("want error containing %q, got %q", tc.want, errText(err))
			}
		})
	}
}

func TestSpawnCaps(t *testing.T) {
	var none *Spec
	if c, h, d := none.SpawnCaps(); c != 1 || h != DefaultSpawnsPerHour || d != DefaultSpawnsPerDay || none.SpawnSubPool() != 0 || none.MaySpawn("x") {
		t.Fatal("a nil spec has the defaults, no sub-pool and spawns nothing")
	}
	s := &Spec{Spawns: &AllowList{Allow: []string{"w"}}, Limits: &Limits{Spawns: &SpawnLimits{Concurrent: 3, PerHour: 2}}}
	if c, h, d := s.SpawnCaps(); c != 3 || h != 2 || d != DefaultSpawnsPerDay || s.SpawnSubPool() != 3 || !s.MaySpawn("w") || s.MaySpawn("x") {
		t.Fatal("caps, sub-pool or allow list wrong")
	}
	if (&Spec{Limits: &Limits{Spawns: &SpawnLimits{Concurrent: 3}}}).SpawnSubPool() != 0 {
		t.Fatal("no spawns.allow, no sub-pool")
	}
}

func TestSpec_TurnBudget(t *testing.T) {
	var nilSpec *Spec
	for _, tc := range []struct {
		s    *Spec
		want int
	}{
		{nilSpec, DefaultTurnsPerDay},
		{&Spec{}, DefaultTurnsPerDay},
		{&Spec{Limits: &Limits{}}, DefaultTurnsPerDay},
		{&Spec{Limits: &Limits{TurnsPerDay: 7}}, 7},
	} {
		if got := tc.s.TurnBudget(); got != tc.want {
			t.Errorf("TurnBudget = %d, want %d", got, tc.want)
		}
	}
}

// personaCases is ADR-0084 amendment A2: every bound and the home syntax, one refusal each.
var personaCases = []struct{ name, persona, want string }{
	{"minimal", "{ display_name: Ada, home: world }", ""},
	{"full", "{ display_name: Ada, role: Keeper, traits: [calm, curious], relations: [{ to: other, kind: mentor }], portrait: ada-1, home: building:app:mountain }", ""},
	{"village", "{ display_name: Ada, home: \"village:oak-hill\" }", ""},
	{"no home", "{ display_name: Ada }", "persona.home"},
	{"bad home", "{ display_name: Ada, home: \"town:x\" }", "persona.home"},
	{"home with upper", "{ display_name: Ada, home: \"village:Oak\" }", "persona.home"},
	{"home bare village", "{ display_name: Ada, home: \"village:\" }", "persona.home"},
	{"home url", "{ display_name: Ada, home: \"building:app:x?y=1\" }", "persona.home"},
	{"home no kind", "{ display_name: Ada, home: \"building:keep-2\" }", "persona.home"},
	{"home nested id", "{ display_name: Ada, home: \"building:svc:agent-fleet/core\" }", ""},
	{"no name", "{ home: world }", "persona.display_name is required"},
	{"long name", "{ display_name: \"" + strings.Repeat("a", 41) + "\", home: world }", "persona.display_name"},
	{"long role", "{ display_name: Ada, role: \"" + strings.Repeat("a", 81) + "\", home: world }", "persona.role"},
	{"control in name", "{ display_name: \"a\\nb\", home: world }", "persona.display_name"},
	{"nine traits", "{ display_name: Ada, home: world, traits: [a, b, c, d, e, f, g, h, i] }", "persona.traits has 9"},
	{"long trait", "{ display_name: Ada, home: world, traits: [\"" + strings.Repeat("a", 41) + "\"] }", "persona.traits[0]"},
	{"url portrait", "{ display_name: Ada, home: world, portrait: \"https://x.y/a.png\" }", "persona.portrait"},
	{"long portrait", "{ display_name: Ada, home: world, portrait: " + strings.Repeat("a", 65) + " }", "persona.portrait"},
	{"unknown kind", "{ display_name: Ada, home: world, relations: [{ to: other, kind: enemy }] }", "persona.relations[0].kind"},
	{"bad to", "{ display_name: Ada, home: world, relations: [{ to: \"Not A Name\", kind: friend }] }", "persona.relations[0].to"},
	{"17 relations", "{ display_name: Ada, home: world, relations: [" + strings.TrimSuffix(strings.Repeat("{ to: other, kind: friend }, ", 17), ", ") + "] }", "persona.relations has 17"},
	{"unknown key", "{ display_name: Ada, home: world, mood: sad }", "mood"},
}

func TestValidate_ReservesConsole(t *testing.T) {
	err := validate("console", &Spec{Abstract: true})
	if err == nil || !strings.Contains(err.Error(), `"console" is reserved`) {
		t.Fatalf("err = %v", err)
	}
	if err := validate("consoles", &Spec{Abstract: true}); err != nil {
		t.Fatalf("consoles: %v", err)
	}
}

func TestValidate_ReservesDefinitions(t *testing.T) {
	err := validate("definitions", &Spec{Abstract: true})
	if err == nil || !strings.Contains(err.Error(), `"definitions" is reserved`) {
		t.Fatalf("err = %v", err)
	}
}
