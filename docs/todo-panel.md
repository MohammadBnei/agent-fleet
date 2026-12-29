# The console's to-do panel is empty

## Cause
Claude Code 2.1.336 (Agent SDK 0.3.336, `worker/package.json:12`) dropped `TodoWrite`:
`claude --tools "TodoWrite Bash Read"` reports `tools:["Bash","Read"]`. Its replacement
(`TaskCreate`/`TaskUpdate`/`TaskList`) enters the list only when
`CLAUDE_CODE_ENABLE_TODO_TOOLS` is set, and nothing in agent-fleet sets it. So no todo
tool_use reaches the transcript and `latestTodos` (`dashboard/src/transcript.ts:671`)
is null for every run.

## What I ruled out
- the relay: `logSdkMessage` relays every assistant `tool_use`.
- `allowedTools`/`disallowedTools`: neither names a todo tool.
- an old pinned SDK: 0.3.336 is pinned and `claude --version` is 2.1.336.
- a definition pod's ceiling: a repo session gets no `tools:` list.
- the panel's plumbing: `useSessionView` feeds `todos` from `latestTodos`.
- model/gateway route: with the flag set the Task tools appear under the same model.

## What the owner wants
Remove the panel, and let the trace take its place (owner, trace `t1` #16, 2026-12-29).
So the TODOS panel goes: `latestTodos` and the `TodoWrite` entry of `PANEL_OWNED_TOOLS`
(`dashboard/src/transcript.ts`), the `todos` field (`useSessionView.ts:80`),
`TodosPanel`/`TickBar` with their call sites, and the step-4 test in
`worker/src/session.test.ts` - the flag it wants is the keep-the-panel fix the owner
rejected.
