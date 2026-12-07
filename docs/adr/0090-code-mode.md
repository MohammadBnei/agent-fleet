# ADR-0090 — Code mode: a Starlark `run_code` tool in the sidecar, grown by measurement

- **Status:** Accepted (owner, 2026-12-07)
- **Date:** 2026-12-07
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

Single lookups tie. Chained flows (list, read each, aggregate) halve the turns and cut cost by 56%, at equal
correctness.

## Decision

### 1. One sidecar tool, `run_code(script)`

- The sidecar hosts a Starlark interpreter in-process. `run_code` runs one script and returns what it prints, plus a
  top-level `result` encoded as JSON, plus one trailing line of counters (time, steps, inner calls, llm calls).
- No second pod, no second process (ADR-0048 §6): the interpreter is a library in the sidecar.

### 2. Inner calls are ordinary tool calls

- The script sees each sidecar tool the session may call as a function of the same name (`view_logs(...)`), with the
  same arguments.
- An inner call goes through the same handler, the same `grantFilter` and the same core authorization as a direct call.
  A tool the session cannot call does not exist in the script either. `run_code` widens nothing; it only removes turns.
- **v1 exposes read-only tools only:** `journal_search`, `list_shared_files`, `list_sessions`, `list_responder_cards`,
  `query_metrics`, `view_logs`, `kubectl_read`, `wait_for_result`. A tool with an effect (send, spawn, publish, write,
  speak, draft, review) is added only when an eval shows a gain and no loss of correctness (§5).

### 3. `llm_query(prompt, data, max_tokens)`

- A cheap model reads `prompt` plus `data` (any Starlark value, sent as JSON) and returns text. Data stays in the
  script's variables; only what the script prints reaches the session's context.
- It goes through the sidecar's existing gateway route and key (ADR-0088). A session with no gateway key has no
  `llm_query`. Its model is `deepseek-v4-1-flash` in v1 (a per-definition field needs a spec change; later).
- Depth 1: the sub-model cannot run code. Per run: at most 10 calls and 20k output tokens.

### 4. Limits and records

- Per run: 5M Starlark steps, 60 s wall time, 50 inner calls, 8 KB printed output (capped per write). `result` is
  shown up to 6000 bytes of JSON. Inner-call arguments are keyword-only. A cyclic or over-100-deep value cannot be
  encoded (`result`, `json_encode`, `llm_query` data, arguments): it is a script error, never a crash.
- Memory, two lines. Starlark has no allocation hook and allows one allocation up to 1 GB (`"ab"*(1<<28)` in a loop
  took 3 GB in 30 steps), so (1) before compiling, every `*`, `+`, `*=` and `+=` is rewritten to a size-checked
  builtin that refuses a repetition or concatenation result over 16 MB (strings and bytes by length, lists and tuples at
  16 bytes an element) before it is built; positions are kept, so errors point at the script. An augmented assignment
  on a target with a call in it (`x[f()] += 1`) is refused: write `x = x + y`. (2) One process-wide watchdog polls the
  live heap every 20 ms while any run is active and cancels every active run with "memory limit" above 128 MB. The
  sidecar container's limit is 512Mi (256Mi on a Guaranteed definition pod); that is the backstop for what slips
  between ticks (`str.join`, `%` padding and similar). `llm_query` takes at most 200 KB of prompt plus data.
- The transcript records each run as the tool call it is; its result ends with a counters line naming every inner
  call, so the console shows what the script touched.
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

## Log

- 2026-12-07: v1 scope as above, from evals 1 and 2.
