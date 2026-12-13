package definitions

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// TestRepoDefinitions is the CI check (docs/adr/0062): the same validator core
// runs at sync time, over this repo's own definitions/. A client error, a bad
// path or an invalid non-abstract definition fails the build, so a broken
// definition can never reach a release tag, which is what the provisioner
// reads.
func TestRepoDefinitions(t *testing.T) {
	results, fileErrs := Load(definitionTree(t, "definitions"))
	for _, e := range fileErrs {
		t.Errorf("file error: %v", e)
	}
	seen := map[string]bool{}
	for _, r := range results {
		if r.Err != nil {
			t.Errorf("definition %q is invalid: %v", r.Name, r.Err)
		}
		seen[r.Name] = !r.Abstract && r.Err == nil
		// workspace-base launches its children in auto (docs/adr/0076 §1);
		// none of them narrows mode.
		if seen[r.Name] && (r.Effective.Mode == nil || r.Effective.Mode.Default != "auto") {
			t.Errorf("%s: effective mode %+v, want default auto from workspace-base", r.Name, r.Effective.Mode)
		}
	}
	for _, r := range results {
		// OpenIssue matches owns.repos against an <owner>/<repo> (coreserver/reach.go); a bare name never matches.
		if r.Err == nil && slices.Contains(r.Effective.SidecarTools, "open_issue") {
			for _, repo := range r.Effective.Owns.Repos {
				if !strings.Contains(repo, "/") {
					t.Errorf("%s: owns.repos %q must be <owner>/<repo> for open_issue", r.Name, repo)
				}
			}
		}
	}
	for _, want := range []string{"opus-workspace", "dev-dream-analyst", "dev-notes", "agent-reviewer-agent-fleet", "ops-lead", "ops-worker"} {
		if !seen[want] {
			t.Errorf("%s must be a valid, launchable definition", want)
		}
	}
}

// TestResourceCeilingIsTheLimitRange pins maxMilliCPU/maxMemoryMi to
// limitRange.max in k8s/core.yaml, the namespace ceiling a definition pod is
// admitted under. Above it the pod is rejected at admission and never
// created. Reads a file outside the module: run with -count=1.
func TestResourceCeilingIsTheLimitRange(t *testing.T) {
	b, err := os.ReadFile("../../../k8s/core.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		LimitRange struct {
			Max struct{ CPU, Memory string } `yaml:"max"`
		} `yaml:"limitRange"`
	}
	if err := yaml.Unmarshal(b, &values); err != nil {
		t.Fatal(err)
	}
	max := values.LimitRange.Max
	cpu, mem := cpuRe.FindStringSubmatch(max.CPU), memoryRe.FindStringSubmatch(max.Memory)
	if cpu == nil || mem == nil {
		t.Fatalf("limitRange.max %+v: want cores or millicores, and Mi or Gi", max)
	}
	milli, _ := strconv.Atoi(cpu[1])
	if cpu[2] == "" {
		milli *= 1000
	}
	mi, _ := strconv.Atoi(mem[1])
	if mem[2] == "Gi" {
		mi *= 1024
	}
	if milli != maxMilliCPU || mi != maxMemoryMi {
		t.Errorf("definition ceiling %dm/%dMi, limitRange.max %s/%s: move them together", maxMilliCPU, maxMemoryMi, max.CPU, max.Memory)
	}
}

// docs/adr/0080 §4: the local stack's game definitions, checked by the same
// loader, as /kind-local lays them out: in place of definitions/. Loaded on
// their own, since that is the whole set the local mirror holds.
func TestLocalKindDefinitions(t *testing.T) {
	results, fileErrs := Load(definitionTree(t, "local/kind/definitions"))
	for _, e := range fileErrs {
		t.Errorf("file error: %v", e)
	}
	launchable, speaker := false, false
	for _, r := range results {
		if r.Err != nil {
			t.Errorf("definition %q is invalid: %v", r.Name, r.Err)
		}
		if r.Name == "dev-speaker" && r.Err == nil {
			// docs/adr/0084 amendment A9: a standing character with the Speak grant and a persona at home in the world.
			e := r.Effective
			speaker = e.Lifecycle != nil && slices.Equal(e.Lifecycle.Allow, []string{"standing"}) && slices.Contains(e.SidecarTools, "speak") &&
				e.Persona != nil && e.Persona.Home == "world"
		}
		if r.Name == "game-ukubi-game" && !r.Abstract && r.Err == nil {
			launchable = r.Effective.Mode != nil && r.Effective.Mode.Default == "auto"
		}
	}
	if !launchable {
		t.Error("game-ukubi-game must be a valid, launchable definition in auto")
	}
	if !speaker {
		t.Error("dev-speaker must be a valid standing definition with the speak grant and home: world")
	}
}

// docs/adr/0084 amendment A9: dev-speaker is the local stack's, never production's. Production reads definitions/ at the
// provisioner's release tag, whole; so the file must not be in it, no definition there may take its name, and nothing
// that ships (the provisioner, core, k8s/) may read the local tree.
func TestDevSpeakerIsKindLocalOnly(t *testing.T) {
	results, _ := Load(definitionTree(t, "definitions"))
	for _, r := range results {
		if r.Name == "dev-speaker" {
			t.Errorf("definitions/ defines %q: production would load it", r.Name)
		}
	}
	root := os.DirFS("../../..")
	if _, err := fs.Stat(root, "definitions/dev-speaker.yaml"); err == nil {
		t.Error("definitions/dev-speaker.yaml exists")
	}
	if _, err := fs.Stat(root, "local/kind/definitions/dev-speaker.yaml"); err != nil {
		t.Errorf("the kind-local copy is missing: %v", err)
	}
	for _, dir := range []string{"k8s", "provisioner", "core/cmd", "core/internal", "packs", "fleet-shared", ".github"} {
		err := fs.WalkDir(root, dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || strings.HasSuffix(p, "_test.go") || strings.Contains(p, "node_modules") {
				return err
			}
			b, err := fs.ReadFile(root, p)
			if err == nil && (strings.Contains(string(b), "local/kind/definitions") || strings.Contains(string(b), "dev-speaker")) {
				t.Errorf("%s names the kind-local definitions: only /kind-local's mirror.sh may", p)
			}
			return err
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

// definitionTree reads dir under the repo root as the provisioner would list
// definitions/, keyed by its definitions/ path.
func definitionTree(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	root := os.DirFS("../../..")
	files := map[string][]byte{}
	total := 0
	err := fs.WalkDir(root, dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		// The provisioner's ReadDefinitions fails the WHOLE listing on a
		// non-regular file or an oversize one, so CI must refuse them too
		// (provisioner/internal/git/git.go maxDefinitionFile/Total).
		if !d.Type().IsRegular() {
			t.Errorf("%s is not a regular file: the provisioner refuses the whole listing", p)
			return nil
		}
		b, err := fs.ReadFile(root, p)
		if total += len(b); len(b) > 64<<10 || total > 1<<20 {
			t.Errorf("%s: over the provisioner's 64 KiB per-file or 1 MiB total limit", p)
		}
		files[path.Join("definitions", strings.TrimPrefix(path.Clean(p), dir))] = b
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// TestOpsLeadToolsStayReviewed: ops-lead is the game's agent central, so it speaks. Its tool set is an explicit
// allowlist, so a new sidecar tool has to be added here on purpose (docs/adr/0084 A11). This is not the
// prompt-injection test; that one waits for the ask-bar slice.
func TestOpsLeadToolsStayReviewed(t *testing.T) {
	results, _ := Load(definitionTree(t, "definitions"))
	for _, r := range results {
		if r.Name != "ops-lead" {
			continue
		}
		if r.Err != nil {
			t.Fatal(r.Err)
		}
		if !slices.Contains(r.Effective.SidecarTools, "speak") {
			t.Error("ops-lead must have speak")
		}
		allowed := []string{"AskUserQuestion", "set_session_meta", "draft_card", "memory_write", "spawn_worker",
			"wait_for_result", "open_issue", "view_logs", "query_metrics", "speak", "kubectl_read", "run_code",
			"forge_list", "forge_read", "forge_comment", "forge_ci"}
		for _, tool := range r.Effective.SidecarTools {
			if !slices.Contains(allowed, tool) {
				t.Errorf("ops-lead tool %q is not in the reviewed B·C set", tool)
			}
		}
		return
	}
	t.Fatal("ops-lead not loaded")
}

// The owner's Mac drives worker-ukubi-game (docs/adr/0066 §3): a client with no gate answers, and the worker takes both
// the foreman's Invoke (single-shot) and the Mac's Open (resident).
func TestMacClientDrivesWorkerUkubiGame(t *testing.T) {
	results, clients, fileErrs := LoadAll(definitionTree(t, "definitions"))
	for _, e := range fileErrs {
		t.Errorf("file error: %v", e)
	}
	var mac *Client
	for i := range clients {
		if clients[i].Name == "mac" {
			mac = &clients[i]
		}
	}
	if mac == nil || mac.Spec.TokenRef != "FLEET_CLIENT_TOKEN_MAC" || mac.Spec.Answers != "none" || !slices.Equal(mac.Spec.Definitions, []string{"worker-ukubi-game", "worker-ukubi-ui"}) {
		t.Fatalf("mac client = %+v", mac)
	}
	for _, r := range results {
		if r.Name != "worker-ukubi-game" {
			continue
		}
		if r.Err != nil {
			t.Fatal(r.Err)
		}
		for _, lc := range []string{"single-shot", "resident"} {
			if !slices.Contains(r.Effective.Lifecycle.Allow, lc) {
				t.Errorf("worker-ukubi-game must allow %s: %v", lc, r.Effective.Lifecycle.Allow)
			}
		}
		if !slices.Contains(r.Effective.Credentials.Egress, "registry.npmjs.org") {
			t.Errorf("egress %v lacks registry.npmjs.org", r.Effective.Credentials.Egress)
		}
		if !slices.Contains(r.Effective.Credentials.Egress, "forge-npm") {
			t.Errorf("egress %v lacks forge-npm", r.Effective.Credentials.Egress)
		}
		return
	}
	t.Fatal("worker-ukubi-game not loaded")
}

// docs/adr/0091 step 6a ships in two PRs: this loader first, then bridge.yaml's agent:<role>@<repo> actor. Until then
// the checked-in client file must stay loadable by a core from before the change, whose rule for an agent: actor was
// agent:<definition> alone, or its whole bridge client is rejected.
func TestBridgeClientLoadsUnderThePreviousRule(t *testing.T) {
	b, err := os.ReadFile("../../../definitions/clients/bridge.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Spec ClientSpec `yaml:"spec"`
	}
	if err := yaml.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	for _, a := range f.Spec.Actors.Allow {
		if n, ok := strings.CutPrefix(a, "agent:"); ok && !nameRe.MatchString(n) {
			t.Errorf("actors.allow %q would be rejected by a core without agent:<role>@<repo>", a)
		}
	}
}
