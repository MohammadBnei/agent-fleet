// Package roles is docs/adr/0091 §1 and §7: a session is role x repo x model. A role is a prompt preset in Go, and
// Spec builds the AgentSpec core pins on the session row at create. The presets are in this one file.
package roles

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

const (
	Dev      = "dev"
	Reviewer = "reviewer"
	Ops      = "ops"
)

// Standing is the lifecycle of a character (docs/adr/0084).
const Standing = "standing"

// ModelCeiling must stay a subset of the console's validModels (dashboard/ceiling_test.go), or a session could name
// a model the console would refuse. Gateway ids (internal/models) ride the llm-gateway, not the subscription.
// definitions.ModelCeiling is this slice until the definitions go (ADR-0091 step 12).
var ModelCeiling = []string{"claude-opus-5-5", "claude-opus-5", "claude-sonnet-5", "claude-haiku-4-5",
	"zai-org-glm-5", "z-ai-glm-5-3", "kimi-k2-7-code", "qwen3-coder-480b-a35b-instruct-turbo", "deepseek-v4-1-flash"}

// SidecarTools is every sidecar tool a session can be offered. Core checks each call against the session's trust set
// (ADR-0086 §2); that check is the wall, not this list. definitions.sidecarCeiling is this slice.
var SidecarTools = []string{"AskUserQuestion", "send_message", "wait_for_messages", "set_session_meta", "publish_event", "draft_card", "submit_review", "memory_write",
	"spawn_worker", "wait_for_result", "open_issue", "list_responder_cards", "view_logs", "query_metrics", "speak", "kubectl_read", "run_code",
	"forge_list", "forge_read", "forge_comment", "forge_ci"}

// standingOnly follow the lifecycle (ADR-0084 §6); submitReview follows the reviewer role alone.
var standingOnly = []string{"spawn_worker", "memory_write", "speak"}

const submitReview = "submit_review"

type preset struct {
	prompt string
	model  string
}

var presets = map[string]preset{
	Dev: {
		model: "deepseek-v4-1-flash", // today's worker model, definitions/worker-ukubi-game.yaml
		prompt: `Work on a feature branch and open a PR with ` + "`tea`" + `. Never merge, and never push the default branch or a tag: the owner merges.
Commit with a Conventional Commit subject, one commit per concern. Push early and after every milestone: a run can end early, and anything not pushed is lost.
Report the PR URL and whether the checks pass in your last message. If the job cannot be done, or you need a decision, say so and ask.`,
	},
	Reviewer: {
		model: "deepseek-v4-1-flash",
		prompt: `Read the PR, review it against the repo, and post the verdict with submit_review. You change no code.
Judge the diff, not the author's report: check that the change does what the PR says, and that its tests would fail if it broke.`,
	},
	Ops: {
		model: "deepseek-v4-1-flash",
		prompt: `Watch the cluster, find causes, and open issues and PRs for the fixes. Read before you change anything, and say what you saw.
A change that touches the cluster asks a human first.`,
	},
}

// repoNotes are appended to the preset for one repo (ADR-0091 §2).
var repoNotes = map[string]string{
	"infra-bootstrap": "This repo is PR only: push `HEAD:refs/for/main/<topic>`; never push a branch; never `tea pulls create`.",
}

// Spec builds a role session's AgentSpec and its sha. model "" takes the role's default; one outside ModelCeiling
// is refused. trustSet is validated and pinned with the row but does not change the spec: what a trust set may do is
// checked per call by core, not listed here. A reviewer is offered submit_review and no other role is.
func Spec(role, repo, model, trustSet, lifecycle string) (*agentfleetv1.AgentSpec, string, error) {
	p, ok := presets[role]
	if !ok {
		return nil, "", fmt.Errorf("unknown role %q", role)
	}
	if trustSet == "" || strings.Trim(trustSet, "ABC") != "" {
		return nil, "", fmt.Errorf("trust set %q is not made of A, B and C", trustSet)
	}
	if model == "" {
		model = p.model
	}
	if !slices.Contains(ModelCeiling, model) {
		return nil, "", fmt.Errorf("model %q is not in the fleet's ceiling", model)
	}
	var tools []string
	for _, t := range SidecarTools {
		switch {
		case t == submitReview && role != Reviewer:
		case slices.Contains(standingOnly, t) && lifecycle != Standing:
		default:
			tools = append(tools, t)
		}
	}
	prompt := p.prompt
	if n := repoNotes[path.Base(repo)]; n != "" {
		prompt += "\n\n" + n
	}
	spec := &agentfleetv1.AgentSpec{SidecarTools: tools, ModelAllow: []string{model}, SystemPromptAppend: prompt}
	// As coreserver.agentSpec does: only standing and single-shot are sent, so a resident spec stays unchanged.
	if lifecycle == Standing || lifecycle == "single-shot" {
		spec.Lifecycle = lifecycle
	}
	sha, err := SHA(spec)
	return spec, sha, err
}

// SHA is the hash of the deterministic encoding of a spec: the pin the worker echoes (docs/adr/0066 §8).
func SHA(spec *agentfleetv1.AgentSpec) (string, error) {
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(spec)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}
