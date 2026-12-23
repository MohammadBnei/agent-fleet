package agentsvc

import (
	"context"
	"time"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// restMoves is whose move it is once a run's turn is over, by what the session is for.
var restMoves = map[string]agentfleetv1.RunMove{
	"resident":        agentfleetv1.RunMove_RUN_MOVE_OWNER, // its next message
	singleShot:        agentfleetv1.RunMove_RUN_MOVE_FLEET, // core closes it
	sessions.Standing: agentfleetv1.RunMove_RUN_MOVE_NONE,  // a character rests until someone talks to it
}

// moveSince is what the state status() derives says about a run: whose move it is, and since when. "error" is not
// here: it needs a run with no pod, no place in the queue and no open question, which LiveRuns does not return.
func moveSince(state string, r *sessions.Run) (agentfleetv1.RunMove, *time.Time) {
	switch state {
	case stateQueued:
		return agentfleetv1.RunMove_RUN_MOVE_FLEET, r.QueuedAt
	case "loading":
		return agentfleetv1.RunMove_RUN_MOVE_FLEET, r.LastActiveAt
	case "working":
		return agentfleetv1.RunMove_RUN_MOVE_AGENT, r.TurnStartedAt
	case "waiting":
		return agentfleetv1.RunMove_RUN_MOVE_OWNER, r.AskedAt
	case "idle":
		return restMoves[deref(r.Lifecycle, "resident")], r.LastActiveAt
	}
	return agentfleetv1.RunMove_RUN_MOVE_UNSPECIFIED, nil
}

// toolKinds is the kind a tool is shown as. A tool that is not here is OTHER, so a name nobody reviewed (a repo's own
// MCP server) never reaches a client.
var toolKinds = map[string]agentfleetv1.RunActionKind{
	"Read": agentfleetv1.RunActionKind_RUN_ACTION_KIND_READ,
	"Glob": agentfleetv1.RunActionKind_RUN_ACTION_KIND_READ,
	"Grep": agentfleetv1.RunActionKind_RUN_ACTION_KIND_READ,

	"Edit":         agentfleetv1.RunActionKind_RUN_ACTION_KIND_EDIT,
	"Write":        agentfleetv1.RunActionKind_RUN_ACTION_KIND_EDIT,
	"NotebookEdit": agentfleetv1.RunActionKind_RUN_ACTION_KIND_EDIT,

	"Bash":                               agentfleetv1.RunActionKind_RUN_ACTION_KIND_COMMAND,
	"mcp__agent-fleet-sidecar__run_code": agentfleetv1.RunActionKind_RUN_ACTION_KIND_COMMAND,

	"WebFetch":  agentfleetv1.RunActionKind_RUN_ACTION_KIND_WEB,
	"WebSearch": agentfleetv1.RunActionKind_RUN_ACTION_KIND_WEB,

	"Agent":                                  agentfleetv1.RunActionKind_RUN_ACTION_KIND_DELEGATE,
	"Task":                                   agentfleetv1.RunActionKind_RUN_ACTION_KIND_DELEGATE,
	"mcp__agent-fleet-sidecar__spawn_worker": agentfleetv1.RunActionKind_RUN_ACTION_KIND_DELEGATE,

	"ExitPlanMode": agentfleetv1.RunActionKind_RUN_ACTION_KIND_ASK,
	"mcp__agent-fleet-sidecar__AskUserQuestion": agentfleetv1.RunActionKind_RUN_ACTION_KIND_ASK,
	"mcp__agent-fleet-sidecar__draft_card":      agentfleetv1.RunActionKind_RUN_ACTION_KIND_ASK,
}

// WatchRuns sends every live run, then each one that changed and each that ended, until the stream's age is up.
func (s *Server) WatchRuns(ctx context.Context, _ *connect.Request[agentfleetv1.WatchRunsRequest], stream *connect.ServerStream[agentfleetv1.WatchRunsResponse]) error {
	if err := ownerOnly(ctx); err != nil {
		return err
	}
	return watchSet(ctx, (*agentfleetv1.Run).GetId, s.runs, func(changed []*agentfleetv1.Run, removed []string) error {
		return stream.Send(&agentfleetv1.WatchRunsResponse{Runs: changed, Removed: removed})
	})
}

func (s *Server) runs(ctx context.Context) ([]*agentfleetv1.Run, error) {
	rows, err := s.sessions.LiveRuns(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*agentfleetv1.Run, len(rows))
	for i := range rows {
		out[i] = runProto(&rows[i])
	}
	return out, nil
}

func runProto(r *sessions.Run) *agentfleetv1.Run {
	state := status(&r.Session).GetState()
	move, since := moveSince(state, r)
	return &agentfleetv1.Run{
		Id: r.ID, Repo: r.Repo, Role: deref(r.Role, ""), Model: deref(r.Model, ""), Title: deref(r.Title, ""),
		State: state, StateSince: timeOrEmpty(since), Move: move,
		LastAction: actionProto(r.LastCall), LastEventAt: timeOrEmpty(r.LastActiveAt),
	}
}

func actionProto(c *sessions.ToolCall) *agentfleetv1.RunAction {
	if c == nil {
		return nil
	}
	a := &agentfleetv1.RunAction{
		Kind:   agentfleetv1.RunActionKind_RUN_ACTION_KIND_OTHER,
		Result: agentfleetv1.RunActionResult_RUN_ACTION_RESULT_OPEN,
		At:     timeOrEmpty(&c.StartedAt),
	}
	if k, ok := toolKinds[c.Tool]; ok {
		a.Kind = k
	}
	if c.EndedAt != nil {
		a.Result, a.At = resultProto(c.Failed), timeOrEmpty(c.EndedAt)
	}
	return a
}

// resultProto never guesses: a result whose outcome could not be read is UNSPECIFIED, not OK.
func resultProto(failed *bool) agentfleetv1.RunActionResult {
	switch {
	case failed == nil:
		return agentfleetv1.RunActionResult_RUN_ACTION_RESULT_UNSPECIFIED
	case *failed:
		return agentfleetv1.RunActionResult_RUN_ACTION_RESULT_FAILED
	}
	return agentfleetv1.RunActionResult_RUN_ACTION_RESULT_OK
}
