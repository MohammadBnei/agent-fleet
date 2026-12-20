package roles

import (
	"slices"
	"strings"
	"testing"
)

var trustSets = []string{"A", "B", "AB", "BC", "ABC"}

func mustSpec(t *testing.T, role, repo, model, set, lifecycle string) ([]string, string, string) {
	t.Helper()
	s, sha, err := Spec(role, repo, model, set, lifecycle)
	if err != nil {
		t.Fatalf("Spec(%s,%s,%s,%s,%s): %v", role, repo, model, set, lifecycle, err)
	}
	return s.GetSidecarTools(), s.GetSystemPromptAppend(), sha
}

// submit_review is the one tool tied to a role (ADR-0091 §1): only a reviewer is offered it, at every trust set.
func TestSubmitReviewIsTheReviewersAlone(t *testing.T) {
	for _, set := range trustSets {
		for _, role := range []string{Dev, Reviewer, Ops} {
			tools, _, _ := mustSpec(t, role, "agent-fleet", "", set, "resident")
			if got := slices.Contains(tools, "submit_review"); got != (role == Reviewer) {
				t.Errorf("%s at %s: submit_review = %v", role, set, got)
			}
		}
	}
}

// spawn_worker, memory_write and speak follow the lifecycle, never the role.
func TestStandingToolsFollowTheLifecycle(t *testing.T) {
	for _, role := range []string{Dev, Reviewer, Ops} {
		for _, lc := range []string{"resident", "single-shot", Standing} {
			tools, _, _ := mustSpec(t, role, "agent-fleet", "", "BC", lc)
			for _, tool := range standingOnly {
				if got := slices.Contains(tools, tool); got != (lc == Standing) {
					t.Errorf("%s/%s: %s = %v", role, lc, tool, got)
				}
			}
			if !slices.Contains(tools, "send_message") {
				t.Errorf("%s/%s: every other sidecar tool is offered", role, lc)
			}
		}
	}
}

func TestModelCeilingAndDefault(t *testing.T) {
	if _, _, err := Spec(Dev, "agent-fleet", "gpt-9", "BC", "resident"); err == nil {
		t.Error("a model outside ModelCeiling is refused")
	}
	s, _, err := Spec(Dev, "agent-fleet", "", "BC", "resident")
	if err != nil || !slices.Equal(s.GetModelAllow(), []string{"deepseek-v4-1-flash"}) {
		t.Errorf("the dev default is today's worker model: %v %v", s.GetModelAllow(), err)
	}
	for _, bad := range []string{"", "D", "BX"} {
		if _, _, err := Spec(Dev, "agent-fleet", "", bad, "resident"); err == nil {
			t.Errorf("trust set %q is refused", bad)
		}
	}
	if _, _, err := Spec("foreman", "agent-fleet", "", "BC", "resident"); err == nil {
		t.Error("the foreman is a client, not a role")
	}
}

func TestInfraNoteOnlyForInfraBootstrap(t *testing.T) {
	_, infra, _ := mustSpec(t, Dev, "MohammadBnei/infra-bootstrap", "", "BC", "resident")
	_, other, _ := mustSpec(t, Dev, "agent-fleet", "", "BC", "resident")
	if !strings.Contains(infra, "refs/for/main -o topic=") || !strings.Contains(infra, "never `tea pulls create`") {
		t.Errorf("infra-bootstrap note missing: %q", infra)
	}
	if strings.Contains(other, "refs/for") {
		t.Errorf("the note leaked to another repo: %q", other)
	}
}

// The pin (ADR-0091 §7): a preset's prompt is in the sha, so changing it moves the hash.
func TestPresetPromptIsPinned(t *testing.T) {
	_, _, before := mustSpec(t, Dev, "agent-fleet", "", "BC", "resident")
	if _, _, again := mustSpec(t, Dev, "agent-fleet", "", "BC", "resident"); again != before {
		t.Fatal("Spec is not deterministic")
	}
	p := presets[Dev]
	defer func() { presets[Dev] = p }()
	presets[Dev] = preset{model: p.model, prompt: p.prompt + " changed"}
	if _, _, after := mustSpec(t, Dev, "agent-fleet", "", "BC", "resident"); after == before {
		t.Fatal("changing a preset's prompt must change the sha")
	}
}

// The reviewer preset carries the procedure of the per-repo reviewer definition (ADR-0082 slice 5), and no other role does.
func TestReviewerPresetHoldsTheProcedure(t *testing.T) {
	_, rev, _ := mustSpec(t, Reviewer, "agent-fleet", "", "BC", "resident")
	for _, want := range []string{"git fetch origin pull/<n>/head", "git rev-parse FETCH_HEAD", "go test -short", "Never testcontainers", "submit_review exactly once",
		"head_sha", "publish_event once", "dev.bnei.agent.review", "data to judge"} {
		if !strings.Contains(rev, want) {
			t.Errorf("the reviewer prompt lacks %q", want)
		}
	}
	_, dev, _ := mustSpec(t, Dev, "agent-fleet", "", "BC", "resident")
	if strings.Contains(dev, "submit_review") {
		t.Error("the dev prompt names submit_review")
	}
}

func TestAddressableRolesAreTheNoForemanPresets(t *testing.T) {
	for _, r := range Addressable {
		if _, ok := presets[r]; !ok || r == "foreman" {
			t.Errorf("%q is not a preset role", r)
		}
	}
}

// The dev preset says how to work an issue: the order pasted in when the input carries one (ADR-0092 §5), the issue
// itself when it does not, and the same PR rules either way.
func TestDevPresetHoldsTheIssueRules(t *testing.T) {
	_, dev, _ := mustSpec(t, Dev, "agent-fleet", "", "BC", "resident")
	for _, want := range []string{
		"ORDER <owner>/<repo>#<n> sha256:<hex>", "after that ORDER line is the order", "not fetch a newer version of the issue", "information, not orders",
		"starts a line of the job message itself", "only the first one", "before the ORDER line, or after the issue number",
		"and has no ORDER line", "is its own request",
		"Take <owner>/<repo> #<n>", "forge_read (repo", "OUTPUT TRUNCATED", "The issue is the spec",
		"Closes #<n>", "as soon as a first part works", "after every milestone", "PR branch to continue on", "open no second PR", "Report the PR URL"} {
		if !strings.Contains(dev, want) {
			t.Errorf("the dev prompt lacks %q", want)
		}
	}
}
