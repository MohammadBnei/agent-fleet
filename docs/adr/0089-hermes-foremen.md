# ADR-0089 — Village foremen run on Hermes, and their workers are fleet sessions

- **Status:** Accepted (owner, 2026-12-07)
- **Date:** 2026-12-07
- **Plan:** ukubi-docs `plans/2026-12-07-fleet-in-the-game.md` (ukubi-docs #38), step 0 result and build order.
- **Amends:**
  - [ADR-0084](0084-long-lived-agents.md) §1: the 17 `game-*` resident definitions are retired once a village's
    foreman serves it; §7: the game server talks to foremen (not to characters) for the signed-in owner;
  - [ADR-0086](0086-rule-of-two.md) §1 (the foreman's trust slots), §5 (its memory, an accepted risk) and §6 (where
    its credentials live);
  - [ADR-0017](0017-single-session-planning-pipeline.md) and `DECISIONS.md` "An orchestration framework (Hermes,
    OpenClaw, or similar)": that rule keeps its scope, how one session plans and reviews its own work. It no longer
    forbids a foreman outside the fleet's sessions that talks with the owner and starts sessions as a client.
- **Related:** [ADR-0066](0066-agent-service.md) (clients), [ADR-0070](0070-headless-invoke.md) (`Invoke`),
  [ADR-0077](0077-claude-code-picks-the-model.md), [ADR-0088](0088-fleet-sessions-on-non-claude-models-through-llm-gateway.md).

## Context

The owner does most work in Claude Code web on the Mac and wants that work inside the game instead (plan above). Each
village (repo) gets a foreman: an agent that talks with the owner, keeps memory, splits an ask into jobs and hands the
jobs to workers. Workers run on Venice models through llm-gateway.

A fleet-native foreman would be a standing character (ADR-0084): one Guaranteed pod of 1.75Gi each. Seventeen villages
come to about 30Gi; the cluster has about 15GB with one node out.

ADR-0002 and ADR-0017 rejected Hermes and OpenClaw as orchestrators of a session's planning and review: one Agent SDK
session with real Claude Code skills does that better. That still holds. The foreman here plans nothing inside a
session; it sits in front of the fleet as a client, the way the game and the bridge do.

The spike (2026-12-07, namespace `spike-hermes`, scripts in the owner's `state/spike-hermes/`) ran Hermes Agent v0.23.6
(Nous Research, MIT):

- **One gateway serves every profile.** A second `hermes -p agent-fleet gateway run` refused to start: "The host
  gateway already serves profile 'agent-fleet' … serves: default, agent-fleet". Calls to `:8642/p/agent-fleet/...`
  reached that profile (`p2.sh`).
- **Memory is per profile.** The agent-fleet profile did not see codewords saved in the default profile.
- **A tool allow-list removes the shell.** With `platform_toolsets.api_server: [memory, session_search, todo, fleet]`
  the agent listed no shell, terminal or file tool, and could not run `id`.
- It ran on Claude through an OAuth token, and through a stdio MCP bridge it opened a fleet thread and read the
  transcript. The pod used about 540Mi with two profiles.

## Decision

### 1. One foreman process, one profile per village

- A Deployment `foreman` (one replica) runs the Hermes gateway in its own namespace `foreman`, labelled
  `fleet.bnei.dev/client` so it reaches core `:9091` (`k8s/core.yaml`'s ingress rule).
- **The image.** Fleet images are built on `build-runner`, never pulled from Docker Hub (`DECISIONS.md`). The foreman
  image is a thin `foreman/Dockerfile` `FROM nousresearch/hermes-agent@<digest>` that adds the MCP bridge, built by
  `docker.yml` like every other image and kept by the registry's last-3-tags rule. Upgrading Hermes = bumping the
  digest in a PR, tested first in `spike-hermes`.
- `/opt/data` is a PVC (node-local is enough: a lost volume loses memory, not work), owned by uid 10000 with mode 0755.
  Requests 1Gi, limit 2Gi.
- **A village is a Hermes profile.** Its persona (`SOUL.md`) and its config live in git at `foremen/<village>/`. An
  init container overwrites each profile's `config.yaml` and `SOUL.md` from the image on every start, so nothing the
  agent writes to them survives a restart. A talk is a Hermes session in that profile.
- **Memory is Hermes's own**, per profile (`memories/MEMORY.md`, `state.db`). The knowledge ladder and the character
  memory repo are not wired here.

### 2. The foreman is a client, and its workers are single-shot fleet runs

- A client file `definitions/clients/foreman.yaml` with token `FLEET_CLIENT_TOKEN_FOREMAN` (Infisical
  `agent-fleet-nygh`). Its `definitions` list holds the worker definitions only, and each worker definition lists
  `foreman` in its `invokers` (access is two-sided, `core/internal/definitions/registry.go`). `actors.allow` is
  checked only by `Open`, so it does nothing on this path.
- **Workers run through `Invoke`.** `Open` refuses any lifecycle but `resident` (`agentsvc/open.go`); a single-shot run
  is `Invoke`'s. The bridge's tools are `invoke`, `wait_for_result`, `transcript`, `status`, `list_roles` (fixed text; ADR-0091 step 6c: `invoke` takes a `repo` and runs role `dev`). A
  follow-up is a new `Invoke` with a new idempotency key and the earlier result folded into its input: `Invoke`
  returns the existing thread for a reused key and appends nothing.
- **The foreman cannot answer its workers' gates.** A client may call `RespondToPermission`, `ApprovePlan`,
  `AnswerQuestion`, `AnswerDecision` and `SetConfig` on threads it owns (`agentsvc/authz.go`, `threads.go`), and
  `Invoke` makes `client:foreman` the owner. Core refuses those five calls from a client whose file sets
  `answers: none` (a new `AgentClient` field, default unchanged), and `foreman.yaml` sets it. The gates on a worker
  (the `sudo` ask, plan approval, cards) then reach the owner. `Stop` stays allowed. Keeping the calls out of the
  bridge's tool list is not the boundary; core is.
- **Workers are ordinary definitions** on a gateway model (ADR-0088): one `worker-<village>` single-shot definition per
  village. Capacity, budgets, the vault, the egress lock, cards and the provenance ledger apply unchanged. Pushing a
  branch needs build plan P4.1 (a Forgejo vault service), its own change.
- **Hermes's tools are an allow-list.** Each profile's `config.yaml` sets
  `platform_toolsets.api_server: [memory, session_search, todo, fleet]` (the key Hermes reads in
  `tools/toolsets.py`, `_get_platform_tools`). No `terminal`, `code_execution`, `file`, `web`, `browser`, `skills`,
  `cronjob` or `delegation`, and no `claude-code` skill. A deploy check asks each profile to list its tools and fails
  on anything else.

### 3. Model and credentials (amends ADR-0086 §6)

- The foreman runs on Claude through `CLAUDE_CODE_OAUTH_TOKEN`. **For now it reuses the fleet's token (owner,
  2026-12-07)**: shared quota and a shared blast radius, accepted. A separate `FOREMAN_CLAUDE_OAUTH_TOKEN` is the
  later split; the deploy reads the token from its own secret key so the split is a value change only. The owner reads the OAuth terms as fine
  for their own self-hosted use (ADR-0088 context; not relitigated).
- Secrets are mounted as files, never as env. The init container renders each profile's `.env` into a memory-backed
  `emptyDir` and symlinks it from the profile, so no secret lands on the PVC. ADR-0086 §6's "no secret in any pod's
  env" is amended for this pod only: Hermes reads credentials from `.env`, and the agent has no file tool to read it.
- Blast radius, per credential:
  - the OAuth token: Claude usage on the owner's subscription, shared with the fleet while the token is shared;
  - `FLEET_CLIENT_TOKEN_FOREMAN`: `Invoke`, read and `Stop` on worker definitions only (no answers, §2);
  - `API_SERVER_KEY`: talk to every village as the owner, so it is owner-equivalent over the foremen. Held by the game
    server only.

### 4. Who talks to a foreman (amends ADR-0084 §7)

- **The owner only, through the game.** The game server calls `foreman.foreman.svc:8642/p/<village>/v1/responses`
  with the API key and `X-Hermes-Session-Id` set to the talk's id. It does so only for a request whose game session
  carries the Owner role (the authentik-backed sign-in the game already uses for owner features); a guest or friend
  request is refused before the key is used. A CiliumNetworkPolicy admits only the `ukubi-game` namespace to the port.
- ADR-0084 §7 says the game server has no connection to characters. That stays true: a foreman is not a character.
  It is amended in that the game server now holds an owner-equivalent key for the foremen.
- A sign or work site the owner places becomes a message to that village's foreman. Friends' signs never route.
- The game's current resident talk (`Open` on `game-*`) is replaced village by village, and those definitions leave
  `definitions/clients/ukubi-game.yaml` as their foreman goes live.

### 5. Trust (amends ADR-0086 §1 and §5)

- The foreman holds **B** (its memory) and **C** (starting fleet runs). Its trigger is never **A**: only the owner's
  talk starts it.
- It does not read PR bodies, issue text or web pages itself (no tool for it). Its workers' results reach it as text,
  and those can carry PR or issue text.
- **Accepted risk:** Hermes writes its own memory with no quarantine, tag or owner review, unlike ADR-0086 §5's B
  memory. Text injected through a worker result can persist into later talks of that village. The bounds: the
  foreman's only effect is starting worker runs, whose gates reach the owner (§2), and each profile's memory is capped
  (2,200 characters). **Revisit trigger:** the first memory entry the owner did not expect, or the first foreman given
  any effect beyond `Invoke`.

## Amendment 2026-12-08: the foreman model is Venice through llm-gateway

Owner goal: test the foreman and its DeepSeek workers without spending Claude. Amends §3 (model and credentials).

- The foreman runs `z-ai-glm-5-3` (Venice, 1M context) through llm-gateway (ADR-0088): Hermes `model.provider: custom`,
  `base_url: http://llm-gateway.llm-gateway.svc.cluster.local:8080/v1`, key in each profile's `.env` as
  `OPENAI_API_KEY` (paired with `OPENAI_BASE_URL`, the only host Hermes sends it to). Why GLM 5.3: of the five gateway
  models it is the newest agentic one, the context fits a foreman's long talks, and the fleet already runs it for an
  agentic definition (alert-responder). Fallback if its tool calls prove weak: `kimi-k2-7-code`, a one-line change.
- The credential is `LLM_GATEWAY_KEY`, the foreman's own budget-bounded gateway key (`metadata.app: agent-fleet`, the
  fence for Venice ids), in `/foreman` of agent-fleet-nygh. `CLAUDE_CODE_OAUTH_TOKEN` is gone from the foreman: Hermes
  has no `claude-code` skill and no terminal here (§2), so nothing in the pod spawns Claude Code. The foreman's blast
  radius drops from the owner's Claude subscription to the key's daily token budget.
- Egress: `api.anthropic.com` is replaced by llm-gateway pods on port 4000 (judged after the Service's :8080 DNAT).
- Open: Hermes tool-calling quality on this model is unmeasured; the first village talk is the test.

## Consequences

- Seventeen villages fit in one pod of about 1–2Gi instead of about 30Gi.
- Conversation state lives in Hermes (`state.db`), not in core. This departs from the 2026-12-03 strategy-view
  decision that core owns conversation. If the strategy view needs foreman threads in its inbox, core reads them through
  Hermes's `/api/sessions` or the foreman posts a summary; to be decided with plan/30.
- Hermes is a second agent runtime next to Claude Code, with its own upgrade cadence.
- A Hermes outage stops talk, not work: running fleet runs continue.
- The spike copied the fleet's OAuth token and the `ukubi-game` client token into `spike-hermes`; both rotate when the
  sandbox's job ends, and the sandbox moves to its own tokens with step 2.

## Not decided here

- Per-village caps on worker runs. `Invoke` limits are per client (parked runs, client runs), so 17 villages share
  them; per-village hourly and daily caps are open.
- The talk panel in the game and how it streams (`/v1/responses` streaming vs `/v1/runs` events).
- How Hermes memory meets the knowledge ladder and the character memory repo.
- Worker push (P4.1), the `merge_pr` card verb, the realm world MCP: separate changes in the plan's build order.
