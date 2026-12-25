# ADR-0090 — Code mode: a Starlark `run_code` tool in the sidecar, grown by measurement

- **Status:** Accepted (owner, 2026-12-07)
- **Date:** 2026-12-07
- **Amended:** 2026-12-08 (owner): §2 covers every granted sidecar tool with an effect cap; new §2b, built-ins through
  the worker's gate.
- **Evidence:** the owner's spike and evals, `~/Code/ukubi/state/spike-starlark/` (README, `eval.py`, `eval2.py`).
- **Related:** [ADR-0048](0048-one-session-one-pod-one-shared-home.md) §6 (no second pod to skip a gate),
  [ADR-0053](0053-the-gate-is-canusetool-not-a-rule-list.md), [ADR-0062](0062-defined-agents.md) (sidecarTools),
  [ADR-0088](0088-fleet-sessions-on-non-claude-models-through-llm-gateway.md) (the gateway route).

## Context

Code mode lets a model write a small program that calls its tools and returns only what it prints, instead of one tool
call per turn. Claude Code's own Code Mode (experimental, Nov 2026) runs only in an interactive terminal and refuses
gateways and proxies, so the fleet cannot use it. The owner wants the fleet to have its own, as an experiment in how a
model uses a sandbox to work with systems, and as a first step toward recursive language models (RLM): context held in
variables, sub-model calls on slices of it.

The spike embedded Starlark (`go.starlark.net`) in a Go MCP server: 13 MB resident, no files, network or imports, step
and wall-time limits that hold. Measured with `claude -p` (Sonnet 5.5) against the live fleet, same tasks, ground truth
from AgentService:

| Eval | Correct (plain / code) | Turns | Context tokens | Cost |
|---|---|---|---|---|
| 1: single lookups (6 tasks) | 6/6 / 6/6 | 18 / 19 | 146k / 136k | $0.64 / $0.61 |
| 2: chained flows (5 tasks) | 5/5 / 5/5 | 48 / 24 | 331k / 133k | $1.46 / $0.64 |
| 3: full flows, built-ins + fleet reads (6 tasks × 4 runs, per-task mean) | 24/24 / 24/24 | 5.2 / 4.2 | 13.2k / 3.6k | $0.070 / $0.031 |

Single lookups tie. Chained flows (list, read each, aggregate) halve the turns and cut cost by 56%, at equal
correctness.
Eval 3 (2026-12-08, after the decision in the Log) adds Bash/Read/Grep/Glob as script builtins against plain Claude
Code on a clone of this repo. Repo- or shell-only tasks tie (one shell pipeline already chains). The task chaining
every thread's transcript with each definition's file costs 4.5x less with 7x less context; overall cost is 56% lower.

## Decision

### 1. One sidecar tool, `run_code(script)`

- `run_code` runs one Starlark script and returns what it prints, plus a
  top-level `result` encoded as JSON, plus one trailing line of counters (time, steps, inner calls, llm calls).
- One child process per `run_code`, no credentials, memory-bounded by rlimit; tool calls are run by the parent. The
  sidecar re-executes its own binary with a hidden argument (`coderun-child`): the interpreter is a library, run in
  that child, not a second pod (ADR-0048 §6 stands: nothing leaves the sidecar's container). The child has an empty
  environment (three Go runtime settings), no gateway key and no network path.
- The child runs only the Starlark script. Every inner tool call and every `llm_query` is a request over the child's
  stdin/stdout (JSON lines, at most 4 MB a message, either way) that the parent carries out with the real handlers,
  grant filter and gateway key, and answers. The parent counts and enforces the call and llm budgets and the 200 KB
  `llm_query` input cap. The child prints and marshals `result` itself, under its rlimit, so the parent receives only
  capped bytes.

### 2. Inner calls are ordinary tool calls

- The script sees each sidecar tool the session may call as a function of the same name (`view_logs(...)`), with the
  same arguments.
- An inner call goes through the same handler, the same `grantFilter` and the same core authorization as a direct call.
  A tool the session cannot call does not exist in the script either. `run_code` widens nothing; it only removes turns.
- *Amended 2026-12-08 (owner: whole workflows in one script).* The script sees **every sidecar tool the session is
  granted**, read or effect: `send_message`, `spawn_worker`, `draft_card`, `speak`, `memory_write`, `open_issue`,
  `get_shared_file_upload_url`, `journal_write`, `set_session_meta`, `submit_review`, the waits and the reads. Never in
  a script: `AskUserQuestion` (no human question from inside a script), `run_code` itself (no recursion), and every
  tool a direct call asks a human for in `plan` (the worker's `PLAN_MODE_STILL_ASKS`: `prompt_agent`, `publish_event`,
  `expose`, `unexpose`, `delete_shared_file`, `request_service`); those stay direct calls. One table,
  `mcpserver.scriptTools`, tags each tool read or effect, and `mcpserver.notInScript` names the excluded ones; a test
  fails when a registered tool is in neither, and a worker test fails when `notInScript` misses a name of
  `PLAN_MODE_STILL_ASKS`.
- **Effect cap:** at most 10 effect calls per run, inside the 50-call total. Core's own limits stay underneath
  unchanged (spawn limits, the forge budgets, the card budget, `speak`'s 20 lines a turn).
- Every effect left in the script is one a direct call never asks a human for, in any mode (the fleet's own tools
  are allowed by `canUseTool`, outside the plan carve-out), so the sidecar runs it with no gate answer. *Corrected
  after review (2026-12-08):* the first build asked the worker's gate over §2b's relay before each effect; that relay
  is unauthenticated, so the agent could answer the check itself. No gate decision depends on a relay answer now.

### 2b. Claude Code's built-ins, decided and run by the worker

- The script has `bash(command, timeout=60)`, `read(path, offset=, limit=)`, `write(path, content)`,
  `edit(path, old, new, replace_all=False)`, `grep(pattern, path=, glob=)` and `glob(pattern, path=)`.
- **The sidecar does not run them.** ADR-0048 §6 holds: there is no second path around the permission gate, and the
  sidecar container has no workspace or toolchain. The sidecar relays each call, in Claude Code's own tool and input
  shape (`Bash` with `command` and `timeout` in ms, `Edit` with `file_path`/`old_string`/...), to the worker over the
  existing local API: the worker long-polls `GET /script-calls` (25 s, 204 when empty) and posts each answer to
  `POST /script-calls/{id}`. A call no worker takes within 10 s fails ("no worker"); an answer counts only while the
  run waits for it.
- **The relay is unauthenticated loopback.** Anything in the pod, the agent's own background `curl` included, can take
  a call or post an answer. That gives the agent nothing it could not do itself (it could run the call in its own
  Bash), but a call it steals and answers runs nowhere the worker sees, so it gets no transcript record. No gate
  decision depends on a relay answer: the sidecar learns only a built-in's output.
- **The worker decides** with `scriptDecision`, which is `fleetDecision`: the function `canUseTool` itself calls for
  every call that is not one of the fleet's own tools (`definitionDecision` for a definition, with its ceiling, path
  checks, grants, island rule and mode; the repo session's `auto` rule otherwise), read with the session's current
  mode, or `plan` after an `EnterPlanMode` (allowed by the gate, or seen in the SDK stream, which can enter plan without
  the callback) until an `ExitPlanMode` is allowed or succeeds, or the mode is switched.
  Deny rules hold first, as the SDK holds them on a direct call: a definition's `tools.deny`, a repo session's
  project `.claude/settings.json` deny rules (fleet-shared's settings carry none). A bare `Edit` or `Write` rule covers every
  path. A Bash deny rule refuses its command anywhere in the text (`cd x && git push`, `sh -c 'git push'`). That is
  text containment, not a parse: `git -C . push`, `git --no-pager push` or `g=git; $g push` get past it, as they get
  past the SDK's prefix rule on a direct call. A deny rule is a guard against the obvious form; ops-lead's real
  boundary for pushes is Forgejo's branch protection. `FLEET_ASK_RULES` are asks, so in `default`
  and `plan` they are refused like any other ask, and in `auto` they run as a direct call does. No new reach, and two
  differences that only narrow:
  - an **ask is a refusal**: the script gets `needs approval: <reason>` and the call does not run. Nothing parks and no
    human is asked from inside a script; the agent makes that call outside the script, where it can be approved.
    A deny returns the denial reason. One-time grants of parked decisions are not spent; remembered grants count.
  - `Edit`/`Write` stay inside the workspace (outside `.git/`, `.claude/` and git config files) in every session,
    also in a repo session's `auto`, where a direct call is not path-checked.
  In `default` and `plan`, `Read`/`Grep`/`Glob` inside the worktree run, as the SDK runs them there without asking.
- **The worker runs** an allowed call in its own container, as Claude Code would: `bash -c` with the session's cwd
  and the very env object the SDK gets (the git hooks, `FLEET_DEFINITION_SHA`, the gateway route's env), in its own
  process group killed at the timeout, after which the answer no longer waits for the pipes; `fs` for read, write and edit;
  `grep -rnIE` and `Bun.Glob` (skipping `node_modules` and `.git`). Claude Code's internal tools are not invoked.
- **Caps:** built-in calls count toward the 50-call total, not the effect cap (the gate bounds them). `bash`'s timeout
  defaults to 60 s, at most 120 s, and never past the run's remaining wall time (so 60 s in practice: the run's wall
  time stays 60 s, under the agent's 90 s MCP timeout). Output returned to the script is capped at 64 KB for bash,
  read and grep, 2000 lines for read and 1000 paths for glob.
- **Records:** each executed call is a log line and two transcript entries shaped like a direct tool use and its
  result (`{id, tool, input, via: "run_code"}`, then `{toolUseId, isError, content}`), so the console shows what the
  script did and pairs it; a refused one is a log line. (Amendment 2026-12-25: a sidecar-tool call and an `llm_query` the script really runs write the same two rows, with the place and source the call read and no prompt, data or output; ADR-0091 amendment 2026-12-25.) glob refuses a pattern with a `..` segment or a leading `/`.

### 3. `llm_query(prompt, data, max_tokens)`

- A cheap model reads `prompt` plus `data` (any Starlark value, sent as JSON) and returns text. Data stays in the
  script's variables; only what the script prints reaches the session's context.
- It goes through the sidecar's gateway route on the session's gateway key, mounted for every session granted
  `run_code` whatever its model: the definition's own key, else the shared definitions key; the console key for repo
  sessions. Never the Claude subscription, and a Claude session's own model traffic stays on the vault path
  (ADR-0088). A session with no gateway key has no `llm_query`. Its model is `deepseek-v4-1-flash` in v1 (a per-definition field needs a spec change; later).
- Depth 1: the sub-model cannot run code. Per run: at most 10 calls and 20k output tokens.

### 4. Limits and records

- Per run: 5M Starlark steps, 60 s wall time, 50 inner calls, 8 KB printed output (capped per write). `result` is
  shown up to 6000 bytes of JSON. Inner-call arguments are keyword-only. A cyclic or over-100-deep value cannot be
  encoded (`result`, `json_encode`, `llm_query` data, arguments): it is a script error, never a crash.
- Memory: the child sets `RLIMIT_DATA` on itself (Linux; before the interpreter starts) to a cap the parent derives
  at run time from the container's cgroup v2 files: `min(128 MiB, memory.max - memory.current - 64 MiB)`, 128 MiB
  where there is no cgroup file or `memory.max` is `max`, and a run is refused with a clear error below a 32 MiB
  floor. The child's `GOMEMLIMIT` is 60% of the cap, with `GOGC=50`, `GOMAXPROCS=2`. One child runs at a time per
  sidecar (a semaphore): a second `run_code` waits up to its own wall time, then errors with "busy", so caps never
  multiply and parent plus child stay inside the container's limit. `RLIMIT_DATA`, not `RLIMIT_AS`: it counts private writable memory
  (the Go heap and stacks), not the address space Go reserves and never touches; a Go program runs normally under it.
  A child that hits it dies; the parent reports "memory limit" and is untouched. This is the bound for single-step
  builtins Starlark cannot meter (`"".join`, `str(l)`, `print(l)`, `json_encode`, `result=` marshalling,
  `list(range(1<<27))`, `.replace`, `%`). The sidecar container allows 512Mi (256Mi Guaranteed); the derived cap
  keeps a child at its limit from taking the container with it. The rlimit is not set under the race detector or off Linux (tests only).
  The parent kills the child with SIGKILL at the 60 s wall-time limit. As a first line that keeps errors friendly,
  every `*`, `+`, `*=` and `+=` is rewritten before compiling to a builtin that refuses a repetition or concatenation
  over 16 MB (strings and bytes by length, lists and tuples at 16 bytes an element) with "result too large" and the
  script's own line. An augmented assignment on a target with a call in it (`x[f()] += 1`) is refused: write
  `x = x + y`. Cost measured on Linux arm64: about 8 ms per run, child peak RSS 13 MB (22 MB with a 200k-element
  list). `llm_query` takes at most 200 KB of prompt plus data.
- The transcript records each run as the tool call it is; its result ends with a counters line naming every inner
  call, so the console shows what the script touched. Each built-in the worker runs is also its own entry (§2b).
- Metrics: `sidecar_code_runs_total{outcome}`, `sidecar_code_inner_calls_total{tool}`,
  `sidecar_code_llm_tokens_total`, served at the sidecar health port's `/metrics` (not yet scraped).

### 5. Grown by measurement

- `run_code` is a sidecar tool like any other: a definition grants it through `sidecarTools`, and repo sessions get it.
- The evals in the spike directory are the gate. A tool joins the script API, or a limit changes, only when an eval
  over representative tasks shows a gain with equal correctness. The result goes in this ADR's log below.

## Consequences

- Chained work (read many, aggregate) costs about half as much, and a session's context stays small.
- The sidecar gains a dependency (`go.starlark.net`) and an interpreter to keep bounded.
- A script can read more per turn than a model would, so the read-only tools' own bounds (the log namespaces, the
  PromQL limits, the journal limits) are what keep it in check, as they are today.
- A script can also act more per turn (2026-12-08): the effect cap, core's own budgets and the worker's gate bound it.
  It acts without a turn boundary between calls, so a human watching sees the calls land, not a chance to stop each
  one; anything that would ask a human still stops the call.

## Log

- 2026-12-07: v1 scope as above, from evals 1 and 2.
- 2026-12-08: owner decision, ahead of an eval: every granted sidecar tool (10 effects a run) and the built-ins through
  the worker's gate (§2, §2b).
- 2026-12-08: eval 3 (`eval3.py`, `eval3-results.json` in the spike directory) confirms the widened scope on full
  flows: equal correctness, 56% lower cost; the gain sits in chained reads, not in single shell pipelines.
