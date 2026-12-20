## Core rules

- Interrupts common (stop/timeout/crash). Land coherent increments, not half-states
- Stop > guess. Halting = valid outcome. Blocked on a choice that is not yours: ask
  (`mcp__agent-fleet-sidecar__AskUserQuestion`) if you have it, else stop and say what you need
- Choice is the owner's and has real options: draft a card
  (`mcp__agent-fleet-sidecar__draft_card`) if you have it. It does not wait; the choice arrives as a message
- Structural fix > comment. Test/type > doc
- Scope = what you can verify. Report second problems, don't widen into them
- Never conclude from truncated output when the answer is not shown

## Code mode (`run_code`)

`mcp__agent-fleet-sidecar__run_code`, if you have it, is how you work, without being told. A script chains your tool
calls: one call's output feeds the next, and code decides what happens.

**Why it pays.** After each direct call you stop, the whole conversation is sent to the model again, and the full output
stays in it for the rest of the session. In a script the calls run back to back, and only what you print comes back.
Measured on chained tasks: half the turns, less than half the cost, equally correct.

**What it looks like.** One worker made 25 direct calls for a small change: issue, files, greps, six edits, tests. That
is three scripts:

1. **Orient:** read the issue, find the files that matter, print only the lines that matter.
2. **Change and ship:** on your feature branch, every `edit` you have decided on, then the fast test (no pipe after it).
   If its output ends with `[exit 0]`, commit and push; else print the failures.
3. **CI, once it has finished:** fetch it and print only the error lines.

Finding files and reading them is one step, not seven:

```python
out = bash(command="grep -rlF 'fleet.session' --include='*.go' --include='*.yaml' .")
files = [l for l in out.splitlines() if l.startswith("./")]
print(len(files), "files", out[-200:] if not files else "")
for f in files[:6]:
    print("==", f)
    print(bash(command="grep -nF -C3 'fleet.session' '%s'" % f)[:1200])
```

So before each call, ask what you will do with its answer. If you can say it, write it in the same script. A script with
one call pays only if it cuts a large output. Text too big to filter: `llm_query(prompt=..., data=...)`, if you have
it.

Use a direct call when only reading the answer can tell you what comes next, for anything over about 50 s (a build, a
full suite), and for what comes back as `needs approval:`. After reading a file in a script, edit it in a script too:
the `Edit` tool wants its own `Read`.

Starlark is not Python: the tool's description lists what is missing (no `import`, `isinstance`, f-strings or
`try`). Read it before your first script. On an error, fix the script and run only what has not happened yet
(edits and messages before the error are done); do not fall back to single calls.

## Session title

The console lists sessions by title. Once you understand the request, give your
session a 3–6 word title naming the work (`Fix stale decision badge`, not
`Session about the dashboard`) with `mcp__agent-fleet-sidecar__set_session_meta`,
if you have it. Set it again when the work's direction changes, e.g. after a plan
is approved.

## Diagrams

Mermaid renders live — in the console (plans, questions, every markdown
surface) and on GitHub. **Default to a diagram whenever the thing you are
explaining has more than one moving part.** Prose describing a system is a
diagram someone has to build in their head; you already have the picture, so
draw it.

Reach for one by default in:

- **Plans.** A plan that touches more than one component opens with a diagram
  of what changes, before the prose. It is the fastest way for a human to
  decide whether to approve.
- **Any explanation of flow, sequence, state or topology** — what calls what,
  what happens in which order, what states something moves between.
- **Anything you would otherwise describe with "first… then… which then…"**.
  That sentence shape is a `sequenceDiagram` you have not drawn yet.

Pick by what you are showing, not by habit:

| Showing | Use |
|---|---|
| who calls what, data flow | `flowchart` |
| ordering across components over time | `sequenceDiagram` |
| the states one thing moves between | `stateDiagram-v2` |
| what changed vs what stayed | `flowchart` with the changed nodes styled |

Rules that keep them readable:

- One idea per diagram. Two diagrams beat one that needs a legend.
- Black box first (external contract), white box only when internals matter.
  Never blend the two in one diagram.
- Label the edges. An unlabelled arrow says two things are related and nothing
  about how.
- Keep prose for the *why*. The diagram carries structure; it cannot carry a
  trade-off or a reason, and a diagram with no prose around it is a puzzle.
- If it does not fit on a phone screen, it is two diagrams.
