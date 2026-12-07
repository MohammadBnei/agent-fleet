# ADR-0089 — Village foremen run on Hermes, and their workers are fleet sessions

- **Status:** Proposed (the owner accepts), 2026-12-07
- **Date:** 2026-12-07
- **Plan:** ukubi-docs `plans/2026-12-07-fleet-in-the-game.md` (ukubi-docs #38), step 0 result and build order.
- **Amends:**
  - [ADR-0084](0084-long-lived-agents.md) §1: the 17 `game-*` resident definitions are retired once a village's
    foreman serves it;
  - [ADR-0086](0086-rule-of-two.md) §1: the foreman's trust slots, stated below;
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

The spike (2026-12-07, namespace `spike-hermes`) ran Hermes Agent v0.23.6 (Nous Research, MIT) in the cluster:

- one gateway process serves every Hermes profile (`/p/<profile>/v1/...`), and memory is per profile;
- it ran on the fleet's Claude OAuth token;
- through a 90-line stdio MCP bridge, using a client token, it opened a fleet thread with `AgentService.Open`, a resident
  pod answered in about 40 s, and Hermes read the transcript;
- the pod used about 540Mi with two profiles.

ADR-0002 and ADR-0017 rejected Hermes and OpenClaw as orchestrators of a session's planning and review: one Agent SDK
session with real Claude Code skills does that better. That still holds. The foreman here plans nothing inside a
session; it sits in front of the fleet as a client, the way the game and the bridge do.

## Decision

### 1. One foreman process, one profile per village

- A Deployment `foreman` (one replica) runs the Hermes gateway in its own namespace `foreman`, labelled
  `fleet.bnei.dev/client` so it reaches core `:9091` (`k8s/core.yaml`'s ingress rule).
- The image is `nousresearch/hermes-agent`, pinned by digest and mirrored to `registry.bnei.lan:5000` like every other
  image.
- `/opt/data` is a PVC (node-local is enough: a lost volume loses memory, not work), owned by uid 10000 with mode 0755.
  Requests 1Gi, limit 2Gi.
- **A village is a Hermes profile.** Its persona (`SOUL.md`) and its config live in git at `foremen/<village>/` in this
  repo. An init container copies them into `/opt/data/profiles/<village>/` at start. A talk is a Hermes session in
  that profile.
- **Memory is Hermes's own**, per profile (`memories/MEMORY.md`, `state.db`). The knowledge ladder and the character
  memory repo are not wired here; a later ADR decides how they meet.

### 2. The foreman is a client, and its workers are fleet sessions

- A client file `definitions/clients/foreman.yaml` with token `FLEET_CLIENT_TOKEN_FOREMAN` (Infisical
  `agent-fleet-nygh`) and `actors.allow: [MohammadBnei]`. Its `definitions` list holds the worker definitions only.
- The foreman reaches core through an MCP server inside its pod: `fleet` with the tools `open`, `transcript`, `status`,
  `list_definitions`. It calls `Open` (thread key, idempotency key, `visibility: private`, `lifecycle`) and `Invoke`.
  Follow-ups reuse the thread key, because a client may not `PostMessage`.
- **Workers are ordinary definitions** on a gateway model (ADR-0088): one `worker-<village>` single-shot definition per
  village, added when the village gets its foreman. Capacity, budgets, the vault, the egress lock, cards and the
  provenance ledger apply to them unchanged. Pushing a branch needs build plan P4.1 (a Forgejo vault service), which is
  its own change.
- **Hermes's own shell and Claude Code are off.** The profiles disable the `terminal`, `code_execution` and browser
  toolsets and the `claude-code` skill. Every effect goes through a fleet session, so nothing escapes the fleet's
  guards. The spike showed a local `claude -p` works; it stays off on purpose.

### 3. Model and credential

- The foreman runs on Claude through `CLAUDE_CODE_OAUTH_TOKEN` (provider `anthropic`). The owner reads the OAuth terms
  as fine for their own self-hosted use (ADR-0088 context; not relitigated).
- The token reaches the pod as a Secret synced from Infisical, written into each profile's `.env` by the init
  container. Hermes reads credentials per profile.
- `API_SERVER_KEY` (Hermes's API bearer) is its own Infisical secret. The game server is its only caller.

### 4. Who talks to a foreman

- **The owner only, through the game.** The game server calls `foreman.foreman.svc:8642/p/<village>/v1/responses`
  with the API key and `X-Hermes-Session-Id` set to the talk's id. A CiliumNetworkPolicy admits only the `ukubi-game`
  namespace to that port.
- A sign or work site the owner places (plan, "World to work") becomes a message to that village's foreman. Friends'
  signs never route.
- The game's current resident talk (`internal/play/agents.go`, `residents.go`, `Open` on `game-*`) is replaced village
  by village. `game-*` definitions are removed from `definitions/clients/ukubi-game.yaml` as their foreman goes live.

### 5. Trust (amends ADR-0086 §1)

- The foreman holds **B** (its memory) and **C** (starting fleet sessions). It never holds **A**: its only input is the
  owner's talk and its own workers' results.
- It does not read PR bodies, issue text or web pages; workers read them. A worker's result reaches the foreman as text,
  and that is the accepted risk, as for ops-lead's spawned workers today.

## Consequences

- Seventeen villages fit in one pod of about 1–2Gi instead of about 30Gi.
- Conversation state lives in Hermes (`state.db`), not in core. This departs from the 2026-12-03 strategy-view
  decision that core owns conversation. If the strategy view needs foreman threads in its inbox, core reads them through
  Hermes's `/api/sessions` or the foreman posts a summary; to be decided with plan/30.
- Hermes is a second agent runtime next to Claude Code, with its own upgrade cadence. Pinning by digest and the spike
  namespace (kept as a sandbox) are how upgrades get tested.
- A Hermes outage stops talk, not work: running fleet sessions continue.

## Not decided here

- The talk panel in the game and how it streams (`/v1/responses` streaming vs `/v1/runs` events).
- How Hermes memory meets the knowledge ladder and the character memory repo.
- Worker push (P4.1), the `merge_pr` card verb, the realm world MCP: separate changes in the plan's build order.
