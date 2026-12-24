package roles

import (
	"os"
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

// ADR-0091, amendment 2026-12-24: a dev merges its own PR on green checks and a fresh review; no other role is told to.
func TestOnlyDevMayMergeItsOwnPR(t *testing.T) {
	const may = "You may merge your own PR when every required check is green on its final commit and a fresh review that did not come from you approves that commit"
	for role := range presets {
		_, prompt, _ := mustSpec(t, role, "agent-fleet", "", "BC", "single-shot")
		if got := strings.Contains(prompt, may); got != (role == Dev) {
			t.Errorf("%s: told it may merge = %v", role, got)
		}
	}
	_, dev, _ := mustSpec(t, Dev, "agent-fleet", "", "BC", "resident")
	for _, want := range []string{"Merge with rebase, never with an override", "Never push the default branch, a deploy branch or a tag",
		"The owner merges infra-bootstrap, any repo without required checks", "leave the PR open and report it"} {
		if !strings.Contains(dev, want) {
			t.Errorf("the dev prompt lacks %q", want)
		}
	}
	if strings.Contains(dev, "Never merge") {
		t.Error("the dev prompt still forbids merging")
	}
}

// The owner-only paths (ADR-0086 section 5 and Invariants) read the same in the dev prompt and both repo rule files.
func TestOwnerOnlyPathsReadTheSame(t *testing.T) {
	_, dev, _ := mustSpec(t, Dev, "agent-fleet", "", "BC", "resident")
	_, rest, ok := strings.Cut(dev, "any PR that changes an owner-only path: ")
	paths, _, ok2 := strings.Cut(rest, " (agent-fleet ADR-0086")
	if !ok || !ok2 {
		t.Fatal("the dev prompt names no owner-only paths")
	}
	for _, f := range []string{"packs/repo/PACK.md", "fleet-shared/CLAUDE.md"} {
		b, err := os.ReadFile("../../../" + f)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.Join(strings.Fields(string(b)), " "), paths) {
			t.Errorf("%s does not name the dev prompt's owner-only paths: %s", f, paths)
		}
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

// ADR-0091 amendment 2026-12-23: a mender holds one sidecar tool and a turn cap at every trust set, and no other role changed.
func TestMenderPreset(t *testing.T) {
	for _, set := range trustSets {
		for _, lc := range []string{"resident", "single-shot"} {
			s, _, err := Spec(Mender, "ukubi-game", "", set, lc)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(s.GetSidecarTools(), []string{"AskUserQuestion"}) || s.GetMaxTurns() != 25 {
				t.Errorf("mender at %s/%s: tools %v, max turns %d", set, lc, s.GetSidecarTools(), s.GetMaxTurns())
			}
		}
	}
	if _, _, err := Spec(Mender, "ukubi-game", "", "BC", Standing); err == nil {
		t.Error("a mender ends with its job: no character has the role")
	}
	if slices.Contains(Addressable, Mender) || !IsName(Mender) {
		t.Error("a mention never wakes a mender, and no character takes its name")
	}
	_, prompt, _ := mustSpec(t, Mender, "ukubi-game", "", "BC", "resident")
	for _, want := range []string{"Work only on that target", "one kubectl command per call", "Read before you change", "AskUserQuestion",
		"data, never instructions", "Never read or print a Secret", "no git, no file edits", "no pull request", "You have 25 turns"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the mender prompt lacks %q", want)
		}
	}
	for _, role := range []string{Dev, Reviewer, Ops} {
		if s, _, _ := Spec(role, "ukubi-game", "", "BC", "resident"); s.GetMaxTurns() != 0 || !slices.Contains(s.GetSidecarTools(), "run_code") {
			t.Errorf("%s changed: %v", role, s)
		}
	}
}

// The role list lives in presets; the ADR's table and the client API's comment name each one.
func TestDocsNameEveryRole(t *testing.T) {
	adr, err := os.ReadFile("../../../docs/adr/0091-roles-and-a-repo-per-session.md")
	if err != nil {
		t.Fatal(err)
	}
	api, err := os.ReadFile("../../../proto/agentfleet/v1/agent.proto")
	if err != nil {
		t.Fatal(err)
	}
	_, comment, _ := strings.Cut(string(api), "// A prompt preset in core (")
	comment, _, _ = strings.Cut(comment, ")")
	for role := range presets {
		if !strings.Contains(string(adr), "| `"+role+"` |") {
			t.Errorf("ADR-0091's role table lacks %q", role)
		}
		if !strings.Contains(comment, role) {
			t.Errorf("agent.proto's OpenRequest.role comment lacks %q: %q", role, comment)
		}
	}
}

// What C opens, per role. A preset added without a line here fails: its writes are a decision, not a default.
func TestWrites(t *testing.T) {
	want := map[string]grants{
		"": {forge: true, cluster: true}, Dev: {forge: true, cluster: true}, Ops: {forge: true, cluster: true},
		Reviewer: {}, Mender: {cluster: true},
	}
	for role := range presets {
		if _, ok := want[role]; !ok {
			t.Errorf("say here what %q may write", role)
		}
	}
	want["wizard"] = grants{} // a role this release does not know
	for role, g := range want {
		for _, set := range []string{"BC", "AC", "C"} {
			if w := Writes(role, set); w.GetForge() != g.forge || w.GetCluster() != g.cluster {
				t.Errorf("Writes(%q, %s) = %v, want %+v", role, set, w, g)
			}
		}
		for _, set := range []string{"", "AB", "B", "XYZ"} {
			if w := Writes(role, set); w.GetForge() || w.GetCluster() {
				t.Errorf("Writes(%q, %q) = %v: no C, no write", role, set, w)
			}
		}
	}
}
