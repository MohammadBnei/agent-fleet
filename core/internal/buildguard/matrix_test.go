// Package buildguard holds no code — only guards against a class of bug
// that has now bitten this repo twice, and that CI cannot catch on its
// own because the failure is *silence*.
//
// Twice on 2026-08-11 a new component was added and wired into only part
// of the CI pipeline:
//
//   - `thot/` gained a ts_proto codegen target in buf.gen.yaml, but no
//     matching `bun install` step, so `buf generate` failed with "no such
//     file or directory" — invisible locally, where node_modules already
//     existed.
//   - `executor/` was added to the pull_request build matrix but not the
//     hardcoded release-tag list, so it built on every PR (where
//     push: false) and was NEVER published. The deployed manifest pointed
//     at an image tag that did not exist, and nothing failed loudly —
//     the pod simply couldn't start.
//
// Both share a shape: the component works everywhere you look, and is
// missing exactly where nobody looks. A test is the only thing that
// notices.
package buildguard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// Both tests read files OUTSIDE this module (.github/, proto/), which Go's
// test cache cannot see. A cached PASS therefore survives edits to the
// very files being guarded — verified live: removing `executor` from
// docker.yml still reported PASS until `-count=1` forced a real run.
//
// A guard that can be silently cached is worth nothing, so both tests
// touch the files through a helper that fails loudly if they are missing,
// and CI must run these with -count=1: .github/scripts/go-test.sh keeps this
// package in its uncached invocation, and TestGoTestScriptRunsBuildguardUncached
// holds it there. If you run them by hand, do the same.

// repoRoot walks up from this package to the module root's parent — the
// agent-fleet checkout itself.
func repoRoot(t *testing.T) string {
	t.Helper()
	// core/internal/buildguard -> core/internal -> core -> repo root
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	return root
}

// TestEveryDockerfileComponentIsWiredIntoCI asserts that every top-level
// directory shipping a Dockerfile is built by an image of the docker.yml job
// calling ukubi-ci's images.yml, with `"dockerfile": "<dir>/Dockerfile"`.
//
// It used to be a "mentioned anywhere" check, and that is how provisioner,
// worker and sidecar went unbuilt from #443 to the next fix: docker.yml still
// named all three, in a comment explaining why they were not built, so the
// guard passed while nothing pushed their images.
func TestEveryDockerfileComponentIsWiredIntoCI(t *testing.T) {
	root := repoRoot(t)

	built := map[string]bool{}
	for _, im := range builtImages(t) {
		built[im.Dockerfile] = true
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read repo root: %v", err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dockerfile := e.Name() + "/Dockerfile"
		if _, err := os.Stat(filepath.Join(root, dockerfile)); err != nil {
			continue
		}
		if !built[dockerfile] {
			t.Errorf(
				"%s ships but no .github/workflows/docker.yml images.yml image has `dockerfile: %s` — "+
					"its image will not be built or pushed, and a manifest referencing it will fail to pull",
				dockerfile, dockerfile)
		}
	}
}

// TestProvisionerPinsReachAManifest: a docker.yml images.yml image pinning `.images.<name>`
// feeds a chart-wrapper's templates/manifests.yaml (k8s/provisioner, and
// k8s/foreman since docs/adr/0089), which swaps the pin into
// every `registry.bnei.lan:5000/agent-fleet-<name>:` ref. A values-key or image
// name that matches no ref would push and pin an image nothing deploys; the
// template fails on it too, but only once ArgoCD renders it.
func TestProvisionerPinsReachAManifest(t *testing.T) {
	root := repoRoot(t)
	var files []string
	for _, dir := range []string{"provisioner", "foreman"} {
		got, err := filepath.Glob(filepath.Join(root, "k8s", dir, "*.yaml"))
		if err != nil || len(got) == 0 {
			t.Fatalf("no manifests under k8s/%s (%v)", dir, err)
		}
		files = append(files, got...)
	}
	var manifests strings.Builder
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		manifests.Write(b)
	}
	n := 0
	for _, im := range builtImages(t) {
		name, ok := strings.CutPrefix(im.ValuesKey, ".images.")
		if !ok {
			continue
		}
		n++
		if im.Image != "agent-fleet-"+name {
			t.Errorf("docker.yml pins .images.%s but builds %q, want agent-fleet-%s", name, im.Image, name)
		}
		if ref := "registry.bnei.lan:5000/agent-fleet-" + name + ":"; !strings.Contains(manifests.String(), ref) {
			t.Errorf("docker.yml pins .images.%s, but no k8s/provisioner or k8s/foreman manifest has %s", name, ref)
		}
	}
	if n != 4 {
		t.Errorf("docker.yml pins %d .images.* images, want 4 (provisioner, worker, sidecar, foreman)", n)
	}
}

// builtImage is one object of the `images` JSON of docker.yml's images.yml call,
// with every key images.yml allows.
type builtImage struct {
	Image      string `json:"image"`
	Dockerfile string `json:"dockerfile"`
	Context    string `json:"context"`
	Target     string `json:"target"`
	ValuesFile string `json:"values-file"`
	ValuesKey  string `json:"values-key"`
	VersionArg bool   `json:"version-arg"`
	ExtraTags  string `json:"extra-tags"`
	BuildArgs  string `json:"build-args"`
}

// builtImages reads every image that docker.yml's images.yml call(s) build.
func builtImages(t *testing.T) []builtImage {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(repoRoot(t), ".github", "workflows", "docker.yml"))
	if err != nil {
		t.Fatalf("read docker.yml: %v", err)
	}
	var w struct {
		Jobs map[string]struct {
			Uses string            `yaml:"uses"`
			With map[string]string `yaml:"with"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(body, &w); err != nil {
		t.Fatalf("parse docker.yml: %v", err)
	}
	var out []builtImage
	for id, j := range w.Jobs {
		if !strings.HasPrefix(j.Uses, ukubiCI+"images.yml@") {
			continue
		}
		var ims []builtImage
		// Unknown keys fail here, not only at release: images.yml rejects them.
		dec := json.NewDecoder(strings.NewReader(j.With["images"]))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&ims); err != nil {
			t.Fatalf("docker.yml job %q: `images` is not a JSON array of images.yml image objects: %v", id, err)
		}
		out = append(out, ims...)
	}
	return out
}

// TestMigrationAndProvisionerImageKeys: the migration hook's tag lives at
// .hooks.migrate.image.tag (not images.yml's default .image.tag, which is core's),
// and core and the provisioner bake the release in as FLEET_VERSION through version-arg.
func TestMigrationAndProvisionerImageKeys(t *testing.T) {
	seen := map[string]builtImage{}
	for _, im := range builtImages(t) {
		seen[im.Image] = im
	}
	if got := seen["agent-fleet-migration"].ValuesKey; got != ".hooks.migrate.image.tag" {
		t.Errorf("agent-fleet-migration values-key = %q, want .hooks.migrate.image.tag", got)
	}
	for _, name := range []string{"agent-fleet-core", "agent-fleet-provisioner"} {
		if !seen[name].VersionArg {
			t.Errorf("%s lacks `version-arg: true`: its FLEET_VERSION would not follow the release", name)
		}
	}
}

// TestEveryGoWorkModuleIsInTheGoWorkflow asserts that every module listed
// in go.work is mentioned in ci.yml.
//
// Third instance of the same shape, found 2026-08-13: `e2e-runner/` was a
// go.work module — building locally, part of `go build ./...` — but had no
// paths-filter entry and no matrix entry in ci.yml, so its Go code was
// never vetted, linted or tested by CI. That code is execmcp, the worker's
// entire build/test sandbox. A test added to it would have reported nothing
// forever.
//
// The sibling test above guards docker.yml against a missing *image*; this
// guards ci.yml against a missing *module*. This one stays a loose
// "mentioned anywhere" check: ci.yml's matrix is computed in shell, so a
// strict parse would be brittle enough to get deleted. It can be fooled by a
// comment the way the docker.yml check was.
func TestEveryGoWorkModuleIsInTheGoWorkflow(t *testing.T) {
	root := repoRoot(t)

	goWork, err := os.ReadFile(filepath.Join(root, "go.work"))
	if err != nil {
		t.Fatalf("read go.work: %v", err)
	}
	workflow, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatalf("read ci.yml: %v", err)
	}
	got := string(workflow)
	lanes, err := os.ReadFile(filepath.Join(root, ".github", "scripts", "ci-lanes.sh"))
	if err != nil {
		t.Fatalf("read ci-lanes.sh: %v", err)
	}
	laneLine := regexp.MustCompile(`(?m)^lane ([a-z]+) `)
	declared := map[string]bool{}
	for _, m := range laneLine.FindAllStringSubmatch(string(lanes), -1) {
		declared[m[1]] = true
	}

	for _, line := range strings.Split(string(goWork), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "./") {
			continue
		}
		// "./proto/gen/go" is generated code compiled as part of its
		// dependents, not a module with its own CI job.
		module := strings.TrimPrefix(line, "./")
		if strings.Contains(module, "/") {
			continue
		}
		if !strings.Contains(got, module) {
			t.Errorf(
				"go.work lists %q but .github/workflows/ci.yml never mentions it — "+
					"its code is never vetted, linted or tested in CI, and any test in it silently never runs",
				module)
		}
		if !declared[module] {
			t.Errorf("go.work lists %q but .github/scripts/ci-lanes.sh has no `lane %s` line — no change ever turns its lane on", module, module)
		}
	}
}

// TestWorkerImageHasProcps asserts the worker image installs procps.
//
// Same shape as the two above — missing exactly where nobody looks. The
// bundled Claude Code CLI kills subprocess trees with tree-kill, which on
// Linux shells out to `ps --ppid <pid>`; oven/bun:1-slim has no `ps`, and
// Bun's spawn throws ENOENT synchronously instead of emitting the 'error'
// event tree-kill expects. The CLI process just dies, and the only symptom
// the fleet sees is "Claude Code process exited with code 1".
func TestWorkerImageHasProcps(t *testing.T) {
	dockerfile, err := os.ReadFile(filepath.Join(repoRoot(t), "worker", "Dockerfile"))
	if err != nil {
		t.Fatalf("read worker/Dockerfile: %v", err)
	}
	if !strings.Contains(string(dockerfile), "procps") {
		t.Error("worker/Dockerfile no longer installs procps — the Claude Code CLI needs `ps` " +
			"to kill subprocess trees, and without it the agent crashes mid-session")
	}
}

// TestEveryCodegenTargetHasAnInstallStep asserts that every local plugin
// buf.gen.yaml resolves out of a component's node_modules has a matching
// dependency install in the workflow that runs `buf generate`.
//
// This is the exact miss that broke the buf job: a plugin path pointing
// into a directory CI never installed. It passes locally forever, because
// the directory is already populated there.
func TestEveryCodegenTargetHasAnInstallStep(t *testing.T) {
	root := repoRoot(t)

	gen, err := os.ReadFile(filepath.Join(root, "proto", "buf.gen.yaml"))
	if err != nil {
		t.Fatalf("read buf.gen.yaml: %v", err)
	}
	goWorkflow, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatalf("read ci.yml: %v", err)
	}
	workflow := string(goWorkflow)

	// Lines look like: `- local: ../worker/node_modules/.bin/protoc-gen-ts_proto`
	for _, line := range strings.Split(string(gen), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "- local: ../") {
			continue
		}
		rest := strings.TrimPrefix(line, "- local: ../")
		component, _, ok := strings.Cut(rest, "/")
		if !ok || component == "" {
			continue
		}
		// The workflow must install that component's deps before running
		// `buf generate`, or the plugin binary won't exist.
		if !strings.Contains(workflow, "working-directory: "+component) {
			t.Errorf(
				"buf.gen.yaml resolves a plugin from %s/node_modules, but ci.yml has no "+
					"`working-directory: %s` install step — `buf generate` will fail in CI with "+
					"\"no such file or directory\" while passing locally",
				component, component)
		}
	}
}

// TestGoTestScriptRunsBuildguardUncached: ci.yml hands every module's tests to
// .github/scripts/go-test.sh, which lets Go's test cache serve most packages.
// This package reads files outside its module, so a cached PASS would survive
// edits to the files it guards. The script must keep it in the -count=1 run.
func TestGoTestScriptRunsBuildguardUncached(t *testing.T) {
	root := repoRoot(t)
	script, err := os.ReadFile(filepath.Join(root, ".github", "scripts", "go-test.sh"))
	if err != nil {
		t.Fatalf("read go-test.sh: %v", err)
	}
	for _, want := range []string{"internal/buildguard", "-count=1"} {
		if !strings.Contains(string(script), want) {
			t.Errorf(".github/scripts/go-test.sh no longer mentions %q — buildguard would run from Go's test cache", want)
		}
	}
	wf, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatalf("read ci.yml: %v", err)
	}
	if !strings.Contains(string(wf), ".github/scripts/go-test.sh") {
		t.Errorf("ci.yml does not run .github/scripts/go-test.sh, so the module tests are not split into cached and -count=1 runs")
	}
}
