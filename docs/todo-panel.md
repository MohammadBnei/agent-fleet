# The console's to-do panel is empty

## The cause

`latestTodos()` (`dashboard/src/transcript.ts`) returns a list only when an
assistant entry is a `TodoWrite` tool_use carrying `input.todos`. Claude Code
2.1.336 (Agent SDK 0.3.336, `worker/package.json`) dropped `TodoWrite` from
its tool list — `claude --tools "TodoWrite Bash Read"` answers with only Bash
and Read — and its replacement (`TaskCreate`/`TaskUpdate`/`TaskList`) enters
the default list only when `CLAUDE_CODE_ENABLE_TODO_TOOLS` is set. Nothing in
the fleet sets it, so no todo tool reaches the agent. The flag alone is not
enough either: the Task tools carry no `todos` array.

## What I ruled out

- the relay: `logSdkMessage` relays every assistant `tool_use`.
- `allowedTools`/`disallowedTools`: neither names a todo tool.
- an old pinned SDK: `worker/package.json` pins 0.3.336; `claude --version` is 2.1.336.
- a definition pod's ceiling: a repo session gets no `tools:` list at all.
- the panel's plumbing: `useSessionView` feeds `todos` from `latestTodos`.

## What the owner wants

Open. Read the Task tools instead (flag + a new reader), keep `TodoWrite` some
other way, or drop the panel? My guess: set the flag and read the Task tools.
