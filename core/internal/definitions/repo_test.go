package definitions

import (
	"io/fs"
	"os"
	"path"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// TestRepoDefinitions is the CI check (docs/adr/0062): the same validator core runs at sync time, over this
// repo's own definitions/. ADR-0091 step 12 retired every definition file: only README.md stays, so the
// provisioner's listing keeps its definitions/ directory. A file is a regression, and the empty set must load.
func TestRepoDefinitions(t *testing.T) {
	tree := definitionTree(t, "definitions")
	for p := range tree {
		if p != "definitions/README.md" {
			t.Errorf("%s: definitions are retired (docs/adr/0091 step 12); only README.md stays", p)
		}
	}
	if _, ok := tree["definitions/README.md"]; !ok {
		t.Error("definitions/README.md must stay: the provisioner errors \"no definitions/ at ref\" without the directory")
	}
	results, fileErrs := Load(tree)
	if len(results) != 0 || len(fileErrs) != 0 {
		t.Errorf("the repo's definitions load as %d results, %d file errors; want none", len(results), len(fileErrs))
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
