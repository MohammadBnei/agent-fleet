package agentsvc

import (
	"testing"
	"time"

	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// Each state a run can be in names its mover and its own clock.
func TestRunProto_StateMoveSince(t *testing.T) {
	at := func(minute int) *time.Time {
		v := time.Date(2026, 12, 23, 9, minute, 0, 0, time.UTC)
		return &v
	}
	str := func(s string) *string { return &s }
	pod, shot := str("POD_PHASE_RUNNING"), str(singleShot)
	for _, tc := range []struct {
		row   sessions.Session
		state string
		move  agentfleetv1.RunMove
		since *time.Time
	}{
		{sessions.Session{QueuedAt: at(4)}, "queued", agentfleetv1.RunMove_RUN_MOVE_FLEET, at(4)},
		{sessions.Session{PodPhase: pod}, "loading", agentfleetv1.RunMove_RUN_MOVE_FLEET, at(1)},
		{sessions.Session{PodPhase: pod, ActivitySeen: true, LastEntryType: str("assistant")}, "working", agentfleetv1.RunMove_RUN_MOVE_AGENT, at(2)},
		{sessions.Session{PodPhase: pod, ActivitySeen: true, LastEntryType: str("question"), PendingDecisions: 1}, "waiting", agentfleetv1.RunMove_RUN_MOVE_OWNER, at(3)},
		{sessions.Session{Lifecycle: shot, ParkDecisions: 1}, "waiting", agentfleetv1.RunMove_RUN_MOVE_OWNER, at(3)},
		{sessions.Session{PodPhase: pod, ActivitySeen: true, LastEntryType: str("result")}, "idle", agentfleetv1.RunMove_RUN_MOVE_OWNER, at(1)},
		{sessions.Session{PodPhase: pod, ActivitySeen: true, LastEntryType: str("result"), Lifecycle: str("resident")}, "idle", agentfleetv1.RunMove_RUN_MOVE_OWNER, at(1)},
		{sessions.Session{PodPhase: pod, ActivitySeen: true, LastEntryType: str("result"), Lifecycle: shot}, "idle", agentfleetv1.RunMove_RUN_MOVE_FLEET, at(1)},
		{sessions.Session{PodPhase: pod, ActivitySeen: true, LastEntryType: str("result"), Lifecycle: str(sessions.Standing)}, "idle", agentfleetv1.RunMove_RUN_MOVE_NONE, at(1)},
	} {
		tc.row.LastActiveAt = at(1)
		got := runProto(&sessions.Run{Session: tc.row, TurnStartedAt: at(2), AskedAt: at(3)})
		if got.GetState() != tc.state || got.GetMove() != tc.move || got.GetStateSince() != timeOrEmpty(tc.since) || got.GetLastEventAt() != timeOrEmpty(at(1)) {
			t.Errorf("%s: %v", tc.state, got)
		}
	}
	if got := runProto(&sessions.Run{Session: sessions.Session{PodPhase: pod}}); got.GetStateSince() != "" || got.GetLastEventAt() != "" || got.GetLastAction() != nil {
		t.Errorf("a run that never spoke: %v, want empty times and no action", got)
	}
}

func TestActionProto(t *testing.T) {
	start := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	end, yes, no := start.Add(time.Minute), true, false
	for _, tc := range []struct {
		call   sessions.ToolCall
		kind   agentfleetv1.RunActionKind
		result agentfleetv1.RunActionResult
		at     time.Time
	}{
		{sessions.ToolCall{Tool: "Bash", StartedAt: start}, agentfleetv1.RunActionKind_RUN_ACTION_KIND_COMMAND, agentfleetv1.RunActionResult_RUN_ACTION_RESULT_OPEN, start},
		{sessions.ToolCall{Tool: "Edit", StartedAt: start, EndedAt: &end, Failed: &no}, agentfleetv1.RunActionKind_RUN_ACTION_KIND_EDIT, agentfleetv1.RunActionResult_RUN_ACTION_RESULT_OK, end},
		{sessions.ToolCall{Tool: "Bash", StartedAt: start, EndedAt: &end}, agentfleetv1.RunActionKind_RUN_ACTION_KIND_COMMAND, agentfleetv1.RunActionResult_RUN_ACTION_RESULT_UNSPECIFIED, end},
		{sessions.ToolCall{Tool: "mcp__someone__else", StartedAt: start, EndedAt: &end, Failed: &yes}, agentfleetv1.RunActionKind_RUN_ACTION_KIND_OTHER, agentfleetv1.RunActionResult_RUN_ACTION_RESULT_FAILED, end},
	} {
		if got := actionProto(&tc.call); got.GetKind() != tc.kind || got.GetResult() != tc.result || got.GetAt() != timeOrEmpty(&tc.at) {
			t.Errorf("%s: %v", tc.call.Tool, got)
		}
	}
}
