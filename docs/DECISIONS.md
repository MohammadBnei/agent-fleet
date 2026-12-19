# DECISIONS

Settled-decisions log for `agent-fleet`. This is the WHY: rationale for
choices that were never really in question, plus a quick-reference list of
things not to propose. It is **not** a spec doc — topology and current
features live in [`ARCHITECTURE.md`](ARCHITECTURE.md). Full alternative-
weighing for anything that had real competing options lives in
[`adr/`](adr/README.md), one file per decision, independently trackable by
status.

Any doc, code, comment, or memory that contradicts this file or an
`Accepted` ADR is overridden by them until the file/ADR itself is updated.

## Reading order (for AI agents)

1. This file (`DECISIONS.md`) — hard prerequisite.
2. [`ARCHITECTURE.md`](ARCHITECTURE.md) for topology/current features.
3. [`adr/`](adr/README.md) for the reasoning behind any specific decision.
4. Then the source itself (`core/internal/`, `provisioner/internal/`,
   `sidecar/internal/`, `worker/src/`).

---

## 1. Locked decisions (no dedicated ADR — never really in question)

- **Bun is the sole JS runtime for `worker/`** — the only remaining TS/Bun
  component (superseded 2026-08-03 by [`adr/0013`](adr/0013-go-fleet-core-and-e2e-provisioner-rewrite.md)
  for `bot/`/`mcp-redis/`, which no longer exist; `core`/`provisioner`/
  `sidecar` are all Go, per [`adr/0019`](adr/0019-shared-pvc-and-unified-provisioner.md)–[`0021`](adr/0021-continuous-streaming-session.md)'s
  rename/redesign of `fleet-core`/`e2e-provisioner` plus the new `sidecar`
  component). No build step for `worker/`'s TypeScript sources — runs
  directly. No npm/pnpm/yarn workspace tooling; `worker/` keeps its own
  `package.json`/`bun.lock`, and each Go module keeps its own `go.mod`
  under the shared `go.work`.
- **The fleet's GitHub identity is the App `ukubi-fleet`, and no pod holds
  its token** ([`adr/0075`](adr/0075-github-app-identity-and-vault-credentials.md)).
  The provisioner alone holds the App key (mounted files) and mints
  installation tokens (`provisioner/internal/github`). Its own clone/fetch
  carries a read-only token in git's `http.extraHeader`; a worker pod gets
  placeholder `GH_TOKEN`/`CLAUDE_CODE_OAUTH_TOKEN`, and Agent Vault injects
  the real token on the wire for `github.com`, `api.github.com` and
  `api.anthropic.com` (repo pods through the sidecar's egress router,
  definition pods through an egress lock). `git` and `gh` in the pod work
  unchanged. No token carries `workflows`.
- **`knowledge_journal` is append-only**, not a mutable shared doc — avoids
  write-conflict issues a shared mutable record would hit across
  concurrently dispatched worker pods. Written only by `core` now (`core`
  is the fleet's sole Postgres-credential holder,
  [`adr/0020`](adr/0020-hub-and-spoke-grpc-worker-sidecar.md) point 1) —
  every other component appends to it via a `CoreService` gRPC call, not a
  direct write.
- **The journal holds agent knowledge, and nothing writes to it
  automatically**
  ([`adr/0055`](adr/0055-the-journal-is-agent-knowledge-not-pod-telemetry.md)).
  `ReportPodEvents` used to append a row per pod phase transition and the
  worker a `session.started`/`stopped`/`failed` row per run — together ~96% of
  the table, read by nothing, each duplicating something already in
  `sessions.pod_phase`, `transcript` or Loki. Both are gone; a crash's error
  moved to the transcript, which is the surface the dashboard actually
  renders. What remains is `agent_note`: a session deliberately writing what
  the next session on that repo needs to know. **Lifecycle bookkeeping is not
  knowledge — if a new event type is machine-generated, it belongs in
  Loki/Prometheus, not here.** Reading it is `journal_search(repo?, query?,
  since?, until?, limit?)` — every argument optional, because "all repos, last
  seven days" is the question it exists to answer.
- **One repo, one version.** ukubi-ci's `release.yml` runs once, in
  `docker.yml`'s `release` job, and tags the commit — the fleet ships as one
  unit even though `worker/`, `core/`, `provisioner/`, `sidecar/` are
  deployed as separate images (`docs/ARCHITECTURE.md` §5, "Which build is
  running").
- **Images come from ukubi-cluster's own registry, built on its own
  hardware.** `registry.bnei.lan:5000` (Zot, Garage-backed), built with
  `buildah` on the `build-runner` LXC — never Docker Hub, never in-cluster
  (buildah cannot extract layers without `CAP_SYS_ADMIN`). LAN-only plain
  HTTP with anonymous pull, so no `imagePullSecrets` anywhere. The registry
  keeps the **last 3 tags** per image plus `latest`; `executor`'s floating
  `:latest` is depended on by `catalog.go` and by infra-bootstrap's thot
  manifest, and is pinned in the retention policy for that reason. See
  infra-bootstrap ADR-0034.
- **Workflow discipline:** all changes via feature branch + PR, no direct
  push to `main`; secrets only via Infisical, fetched at run time, never
  committed.
- **`core` is the sole holder of the Garage S3 credential** backing the
  fleet-wide shared file space — it only ever mints short-lived presigned
  PUT/GET URLs, never proxies file bytes itself. See
  [`adr/0031`](adr/0031-garage-s3-shared-files.md).
- **`thot` is an ordinary worker session, not a special component**
  ([`adr/0037`](adr/0037-thot-is-a-worker-task.md), superseding
  `adr/0035`). A thot session is a worker session on a repo whose `repos`
  row once carried `cluster_access` (since removed); nothing in the create or provision path
  knows it is special, and `Session.kind` is a reserved proto field with no
  writer. Cluster privilege lives in `thot-executor`, a standing service
  holding the ClusterRole — thot pods themselves hold **zero Kubernetes
  credentials**, restoring `adr/0012`'s rule that the component holding
  write-in-git trust never also holds infra-mutation trust. There is **no
  hub-and-spoke exception**: `adr/0020` point 5 holds unqualified again.
  (`adr/0045` briefly made direct dial the general rule so the sidecar could
  reach its own sandbox; with the sandbox merged into the worker pod by
  [`adr/0048`](adr/0048-one-session-one-pod-one-shared-home.md) there is no
  cross-pod dial left, and point 5's "one upstream channel" is once again
  literal — one outbound gRPC connection, MCP entirely on `localhost`.
  `thot-executor` remained the one direct path, and it was ordinary because it
  needed no `core` state.) *2026-12-19: thot-executor is removed
  ([`adr/0091`](adr/0091-roles-and-a-repo-per-session.md) step 12 cleanup);
  session pods read the cluster with the `fleet-read` token (step 11a).*
- **An RPC returns nothing, or the one thing the caller cannot already
  know.** A successful Connect/gRPC call already carries "it worked" in its
  error channel; a `status` field inside the response body is a second
  channel saying the same thing, and two channels means every caller has to
  check both until one of them checks only the wrong one. So an
  acknowledgement is `message FooResponse {}`, not `{status: "ok"}`.

  Where two RPCs genuinely perform the same operation they share one
  response message rather than growing a near-duplicate: `SendMessage`,
  `PostMessage`, `AnswerQuestion` and `RespondToPermission` all append a row
  to `transcript`, so all four return `AppendResponse{seq}` — the seq being
  the correlation key nothing else can compute. buf's default is one
  response type per RPC; overriding it with an explicit
  `buf:lint:ignore RPC_REQUEST_RESPONSE_UNIQUE` is fine when the shapes are
  genuinely one shape, and wrong when they merely look alike today.

  **Rejected: a single universal response type for every RPC.** It reads
  simpler and is worse — folding `AskUserQuestion` and `PromptSession` in
  (both return more than a seq) produces a bag of optional fields where
  nothing says which are set for which call, and a `oneof` or `bytes
  payload` throws away the typed accessors that are the whole reason for
  codegen.

  Enforced by `core/internal/buildguard`'s `TestResponseMessagesCarryInformation`,
  because this one regressed silently: adding `string status = 1` compiles,
  lints, and looks exactly like the response next to it. docs/adr/0048 found
  10 ceremonial responses against 7 already-empty ones, picked between at
  random — and the guard found an 11th in `files.proto` on its first run.
  The rule deliberately does **not** ban `status` outright: `GetE2eStatus`'s
  reports real pod state. It catches only a response whose *entire* content
  is an acknowledgement.
- **A session is the unit, and the first message boots the pod.**
  `CreateSession` makes a row and nothing else; `SendMessage` provisions on
  demand and *then* appends. There is no queue, no lease claim, no retry
  counter and no `status` enum — liveness is `pod_phase`, reconciled against
  Kubernetes every 60s. Ordering is **warm-then-append, never the reverse**:
  `resumeFromSeq` is computed at dispatch, so a message appended before the
  pod exists lands below its cursor and is never delivered. A session with no
  message has no pod, which is what makes "a machine may propose, never open"
  structural rather than conventional. See
  [`adr/0048`](adr/0048-one-session-one-pod-one-shared-home.md).
- **One pod per session, holding the agent and its app.** Builds, tests and
  installs are native `Bash`; the un-prompted set lives in allow-rules in
  `fleet-shared/settings.json`, the same file a CLI user edits, rather than
  being a property of which pod a command lands in. The agent starts and stops
  its own server and calls `expose(port)` to get an HTTPS URL — so the fleet
  no longer stores how to build or run anything. `request_service(kind)` stays
  fleet-side because it needs cluster RBAC and the agent has none. See
  [`adr/0048`](adr/0048-one-session-one-pod-one-shared-home.md).
- **`allowedTools` is load-bearing and stays.** The SDK's MCP tools return
  `behavior: "passthrough"` and its evaluator converts passthrough to `ask`,
  so an absent allowlist would gate `send_message` and the MCP
  `AskUserQuestion` — the agent would need permission to ask for permission.
  The `mcp__agent-fleet-sidecar__*` wildcard covers every present and future
  sidecar tool; explicit per-tool entries beside it are redundant, not
  protective.
- **The fleet leaves the git business.** Per session the provisioner fetches
  the shared clone cache, runs one `git clone --shared` into the session's
  directory, and seeds its config dir. No worktree, no branch, no naming
  convention, no sweep — the agent runs `git checkout -b` and opens its PR
  itself (on Forgejo, by a feature-branch push where the bot has write, else by AGit push). `gc.auto=0` on the cache clones, because a `git gc` there can prune
  objects a live session's `alternates` still references. See
  [`adr/0048`](adr/0048-one-session-one-pod-one-shared-home.md).
- **Storage is split by access pattern, not by uniformity.** Two volumes,
  four subPath mounts: a per-session **RWO volume on a node-local class**
  (`local-path`) carrying `/workspace` and `/cache`, and the shared **RWX
  volume** carrying `/repo-cache` read-only and `/claude-home/<id>` private to
  one session. This is the first time session isolation is a mount boundary
  rather than a directory-naming convention, and it is what stops
  `SyncFleetShared` rewriting `settings.json` and `skills/` under sessions
  that are mid-turn.
  <br>The caches are **per session, not global** — an earlier draft of this
  entry said otherwise. A per-node shared cache is not a shape Kubernetes
  offers, and sharing was never where the measured win came from: node-local
  disk is 107x on bandwidth and ~200x on metadata, so a brand-new session
  installs cold in seconds rather than warm in minutes. Sessions are pinned
  to nodes big enough to hold a working tree (`SESSION_NODE_SELECTOR`), since
  `local-path` is a hostPath on the node's OS disk and its size request is
  advisory — `SESSION_RETENTION` is what actually bounds the disk. See
  [`adr/0048`](adr/0048-one-session-one-pod-one-shared-home.md).
- **Prometheus metrics come from `core` and the provisioner only; worker and
  sidecar telemetry stays in Loki.** Worker pods are single-shot Jobs that
  routinely start and exit between two 30s scrapes, so a counter on them
  samples a random subset of sessions — authoritative-looking and wrong. Loki
  keeps every line regardless of pod lifetime, and `session.ts` already logs
  the SDK's turns/cost/tokens as structured fields. Scraping is by
  **ServiceMonitor**, never `prometheus.io/*` annotations: this cluster's
  Prometheus is the Operator with no `additionalScrapeConfigs`, so
  annotations are inert while looking like configuration. No metric carries
  a `session_id` label. See
  [`adr/0047`](adr/0047-metrics-scoped-to-the-hubs.md).
- **core serves `/metrics` on its own port (9093), never on the gated 8080.**
  The console's OIDC gate wraps the whole mux and cannot tell an in-cluster
  scrape from an anonymous browser, so `/metrics` on 8080 returned 401 to every
  ServiceMonitor scrape and took all of core's targets down. Adding it to the
  gate's exempt list is the forbidden fix: that route matches on host with no
  path constraint, so an exempt path is a public one, and this endpoint names
  every target repo and every RPC method. A port with no IngressRoute needs
  neither an exemption nor a scrape credential. The ServiceMonitor references
  the **named** port, so `extraPorts.metrics` in `k8s/core.yaml` is load-bearing
  — drop it and the scrape silently selects nothing. See
  [`adr/0059`](adr/0059-metrics-off-the-gated-port.md).
- **A session loads `settingSources: ["user", "project"]` — never
  `"local"`.** `"user"` is the provisioner-synced `fleet-shared/` context;
  `"project"` is the target repo's own `CLAUDE.md` and `.claude/skills/`,
  which no worker could see until `adr/0049` (the "target repo's CLAUDE.md
  wins" line in `fleet-shared/CLAUDE.md` described a file the session was not
  loading). `"local"` stays out because `.claude/settings.local.json` is
  gitignored, so nothing about it is reviewable in the PR that lands it.
  `"project"` also merges that repo's `permissions.allow`, which is why the
  fleet carries an `ask` block of its own (in `fleet-shared/settings.json`
  when this was decided, in `worker/src/session.ts`'s `FLEET_ASK_RULES` since
  `adr/0052` — see the next bullet): the SDK
  resolves **deny → ask → allow** and returns on the first match, so a
  user-scope `ask` outranks a project-scope `allow`. `ask` rather than `deny`
  because a human must still be able to approve a `git push` — every result
  is a PR (except definition sessions: `git.mode: push` pushes to its
  branch, pr mode holds no push credential, `adr/0065`). (Since `adr/0061` sessions launch in `auto`, where the worker
  answers this ask itself; a human approves the push only in another mode.)
  There is no specificity tiebreak, so a broad `ask` prefix swallows
  every narrower `allow` beneath it. See
  [`adr/0049`](adr/0049-project-setting-source.md).
- **`auto` is the mode plan approval switches to**, and every mode switch is a
  live control request. A rejected switch is reported to the human instead of
  being logged and silently treated as an allow. The `permissions.ask`
  counterweight above lives in `worker/src/session.ts`'s `FLEET_ASK_RULES`,
  injected through the SDK's `settings` option.
  `allowDangerouslySkipPermissions` is still never passed: it would make plan
  mode auto-allow every write from turn one. See
  [`adr/0052`](adr/0052-auto-mode-and-the-bypass-launch-profile.md).
- **The permission gate is `canUseTool`, not a rule list the SDK
  re-interprets.** Two things are decided in the fleet's own process, above
  whatever the evaluator does: the fleet's **own** tools
  (`mcp__agent-fleet-sidecar__*`, `mcp__playwright__*`) are always allowed —
  otherwise the agent needs permission before it can *ask* for permission,
  which is what shipped — and in `auto` everything is allowed except a `Bash`
  running `rm` or `sudo`. `allowedTools` still lists the MCP tools and is
  still the fast path, but nothing depends on it: 0.3.233 asks for every
  non-read-only MCP tool in `plan` mode, and again under an org-level
  `effectiveMaxPermission` ceiling, both **above** the allow-rule lookup.
  `bypassPermissions` is deleted — it bought only `rm`/`sudo` over `auto`, and
  charged a launch profile for them. See
  [`adr/0053`](adr/0053-the-gate-is-canusetool-not-a-rule-list.md).
- **Defined agents are retired** (ADR-0091 step 12, slice 12e): core deleted `core/internal/definitions` and no longer loads, syncs or stores definitions; what follows is history that the provisioner's remaining code still reflects.
- **Defined agents were reviewed files, judged on their effective spec**
  ([`adr/0062`](adr/0062-defined-agents.md)). `definitions/<name>.yaml` is
  strict-decoded, `extends` replaces whole top-level keys, and the resolved spec
  must sit inside the fleet ceiling in `core/internal/definitions` (modes
  `auto`/`default`/`plan` only, `auto` being the fleet's: the worker runs the SDK
  in `default` so `canUseTool` still sees every call,
  [`adr/0076`](adr/0076-definition-sessions-run-in-auto.md); exact same-site
  embed origins; anchored vault paths). The provisioner reads them **at its release tag**, not `main`,
  so they ship with the core that judges them (a rollout overlap can still mix
  versions: a core never revokes a stored row it cannot decode). A session pins `(name, sha)` and
  warms only while that is the version at the synced commit (an invalid HEAD
  fails closed, never falls back). Definition sessions draw
  from `MAX_AGENT_SESSIONS`, a pool **inside** the global cap. The gate
  becomes: the provisioning message comes from an audience member, a registered
  client, or an allowlisted actor's event via a registered client (P1:
  platform-admins only). ADR 0062 lists which fields are enforced vs inert in P1.
- **A definition session's pod is narrower than a repo session's**
  ([`adr/0064`](adr/0064-definition-pod-profile.md)). The worker container holds
  no `LEASE_ID` and no `GH_TOKEN`, sees only its repo's subPath of the clone
  cache, gets its git identity from the definition's `git.identity`, and no
  fleet-shared `settings.json`; the clone init container never contacts the
  remote. It runs only the default worker image, which refuses Claude Code's own
  cross-session channel there (`FLEET_DEFINITION`, amending `adr/0060`).
  After [`adr/0065`](adr/0065-agent-vault-and-the-definition-egress-lock.md) it
  holds no real secret: placeholders, a per-warm Agent Vault token in its
  proxy URL, the vault CA, and a `CiliumNetworkPolicy` allowing only the vault
  proxy, core's `CoreService` and DNS for both. The provisioner, the vault's
  only client, reconciles each definition's vault from git and mints and
  revokes the tokens; core sends key names, never values. The worker bounds its
  tool surface ([`adr/0067`](adr/0067-shared-and-private-sessions.md) §4):
  `settingSources: ["user"]` (the target repo's allow rules are never read),
  `allowedTools` holding only the definition's `sidecarTools`, built-ins capped at
  a fixed ceiling, `tools.deny` in flag scope, everything else decided in
  `canUseTool`. A definition lease may call only a fixed
  `CoreService` allowlist, nobody may `PromptSession` into a definition session,
  and every lease caller authors `SendMessage` as `agent`/`worker` only. Core
  tears a definition warm down if the create does not confirm
  `definition_profile_applied`. Core now verifies leases on `lease_id` only (ADR-0091 step 12);
  migration 52 drops the unread `sessions.profile_lease_id` column and the
  `agent_definitions` and `definition_model_overrides` tables.

### Since 0065 (pointers; the ADR is the decision)

- [`0066`](adr/0066-agent-service.md) — AgentService: one API for members (`:8080`)
  and registered clients (`:9091`), a fail-closed per-method authz table.
- [`0067`](adr/0067-shared-and-private-sessions.md) — shared and private sessions,
  authorship and taint, and the definition's tool surface in the worker.
- [`0068`](adr/0068-islands.md) — islands: `<fleet-agent>` web components on other
  `bnei.dev` apps, calling AgentService only.
- [`0069`](adr/0069-component-auth-and-network-fences.md) — every gRPC surface needs
  a credential; ingress fences; console CSP; per-request admin check.
- [`0070`](adr/0070-headless-invoke.md) — headless invoke: any session can ask, a
  decision never holds a pod (a single-shot run parks on ADR-0082's stamped
  requests and one-time grants), one structured result (Accepted 2026-10-25;
  amended 2026-11-15, awaiting owner approval: defer spike dropped, per-result
  key, build order; not built).
- [`0071`](adr/0071-events-reach-sessions-through-the-bridge.md) — events reach
  sessions through the bridge (Accepted; the dispatcher and `PublishEvent` are built,
  Alertmanager not yet repointed).
- [`0072`](adr/0072-approval-gated-executor.md) — an approval button runs exactly
  the step it showed (Accepted, not built).
- 0073 — number never used.
- [`0074`](adr/0074-fleet-repos-come-from-github.md) — fleet repos come from GitHub;
  overrides from infra-bootstrap; the console toggles `active`.
- [`0075`](adr/0075-github-app-identity-and-vault-credentials.md) — the fleet acts as
  the GitHub App `ukubi-fleet`; every pod gets its credentials from the vault.
- [`0076`](adr/0076-definition-sessions-run-in-auto.md) — definition sessions run in
  the fleet's `auto`; their allow list grows by remembered approvals (grants).
  Amended 2026-12-08: in `auto` they answer as repo sessions do, all but `rm`/`sudo`.
- [`0077`](adr/0077-claude-code-picks-the-model.md) — Claude Code picks the default
  model; a repo session can pick model and effort.
- [`0078`](adr/0078-core-on-the-bridge.md) — core signs in to the bridge; reserved
  human-facing event types; announcements for opted-in clients (Proposed; the
  announcer and the loader's reserved-type refusal are built).
- [`0079`](adr/0079-provenance-ledger.md) — a provenance ledger: an echo carries its
  writer's trust (Superseded by 0082, never built).
- [`0080`](adr/0080-offline-local-stack.md) — the local stack runs offline: the real
  vault, git `insteadOf` to a local forge, a local owner token (Accepted 2026-10-25,
  built).
- [`0081`](adr/0081-error-keys-in-proto-errors-traced.md) — error keys are declared in
  each service's proto, only where the code alone is ambiguous to a client; an error is
  traced by its trace id (Accepted 2026-10-28, not built).
- [`0082`](adr/0082-decision-cards.md) — decision cards: only an explicit address wakes an
  agent; taint is removed; agents draft cards, which the owner answers by
  choosing an option bound to one effect (Accepted 2026-10-28; slice 1, and
  slice 2's decisions store, read API, `AnswerDecision` and one-time grants
  built; no worker requests a grant yet). Amended 2026-12-12: the owner's
  surface gets the core roster (`ListAgents`/`WatchAgents`) and read, watch
  and post on threads owned by `client:ukubi-game`, browser → core, never
  through the game server (Accepted; not built).
- [`0083`](adr/0083-remote-mcp-for-definitions.md) — a definition may name remote MCP
  servers, through the vault, with an explicit tool list (Proposed 2026-11-15, waiting
  for a named user; not built).
- [`0084`](adr/0084-long-lived-agents.md) — long-lived characters: one pod and one session
  per character, started by the owner and kept up by core; every character is the owner's and
  trusted (guests never reach the fleet, alerts go to ADR-0086's single-shot first responders and
  reach a character only as typed outcomes it reads); the worker's cursor in strict order, resumed
  from the last result; Bash within the definition's ceiling; the owner talks from the game browser
  straight to core (Proposed 2026-11-16; not built). Amended 2026-11-17: an owner-only character API
  on `AgentService` for the game (list, watch, start, stop, thread reads, cards joined to a character;
  steering stays in the console). Depends on [`0086`](adr/0086-rule-of-two.md).

## 2. Forbidden patterns (quick check — full list + reasons in `adr/`)

- **A timeout argument on a blocking MCP tool.** The agent's MCP client aborts a
  request at 60s, and an agent will ask for more. One fixed wait under that
  ceiling, and "not yet" is an answer. See `adr/0058`, `adr/0060`.

- **Trusting an identity header the caller could have set.** `X-authentik-*`
  arrives from a Traefik forwardAuth outpost and is perfectly good for a service
  reachable *only* through Traefik. core is not one — a worker pod reaches it on
  the pod network — so trusting one converts an authorization gap into an
  impersonation gap, which is worse. core verifies its own ID token. See
  `adr/0056`.
- **Gating one route instead of the whole mux.** The console's IngressRoute
  matches on host with no path constraint and there is no second lock in front
  of it any more, so anything the in-app gate exempts is a public endpoint.
  Gating a handler rather than the mux makes every route added later public by
  default. See `adr/0056`.
- **Authorizing a `CoreService` call by looking for a field named
  `session_id`.** `PromptSession` carries `caller_session_id` *and*
  `target_session_id`; `SaveAgentSessionId` carries `session_id` *and*
  `agent_session_id`; `GetSession` calls it `id`. A generic rule is wrong on all
  three, each time in the direction that grants authority. The table is
  explicit and unlisted methods fail closed. See `adr/0057`.
- **Letting an unset secret disable a gate.** Every other optional secret in
  core degrades a feature; auth config must make the process refuse to start,
  because the Infisical operator renders stale or empty Secrets often enough
  that "off when unset" comes up wide open and healthy-looking.
  `FLEET_AUTH_DISABLED=1` is the only way to run without a gate, and it is
  explicit on purpose. See `adr/0056`.
- **A session able to read or write another session's working tree.** One
  private directory per session, enforced by the **mount**, not by naming.
  This was violated for most of the fleet's history: the whole-PVC mount
  existed because a linked worktree's `.git` is an absolute-path gitlink that
  a subPath severs, so isolation was directory naming only — see `adr/0048`.
- **Inferring a permission decision from silence, round completion, or
  free-text sentiment.** `canUseTool` prompts live and blocks for a real,
  structured `RespondToPermission` reply (or an explicit
  `SetPermissionMode` call, itself confirmation-gated for `auto`) — never
  inferred from anything else. `/approve` no
  longer exists — see `adr/0005`, `adr/0027`, `adr/0029`.
- **Appending to a session that has no live pod without warming first** (except a
  long-lived character, which resumes from its last result's cursor, `adr/0084` §4). The
  resume cursor is `MAX(seq)+1` read at provisioning time, so an entry written
  to a cold session lands *below* the next pod's cursor and is undeliverable
  forever — not delivered late. `PostMessage`, `OpenFromProposal`,
  `PromptSession` and `AnswerQuestion` all warm first; `RespondToPermission` is
  the one deliberate exception, because warming stale-closes the permission it
  is answering. See `dashboard.WarmIfIdle`'s own comment and `adr/0058`.
- **Reaping the pod of a session waiting on a PERMISSION.** A permission's
  allow/deny is bound to that pod's live `canUseTool` promise; a question's
  answer is a durable row any later pod can read. The idle sweep knows the
  difference — see `adr/0050`, `adr/0058`. Exempting *questions* too is equally
  wrong: one forgotten question would hold a fifth of the fleet.
- **Reclaiming a session's directory on anything but archive or the
  retention timer.** Stop and idle-timeout tear down the pod and leave the
  tree — that is what makes a session resumable. The underlying lesson from
  `adr/0023` outlives the worktree machinery it was written about:
  uncommitted work was destroyed twice by a design that tied git state to a
  lifecycle event — see `adr/0048`.
- **A `status` field that only means "it worked".** An acknowledgement
  response is `{}`; the error channel already carries success. Guarded by
  `buildguard.TestResponseMessagesCarryInformation` — see §1.
- **The fleet storing what the agent can read off the repo.** Start commands,
  toolchain recipes and profile tables all encoded knowledge that lives in
  the working tree the agent is already sitting in. `request_service` is the
  carve-out and the test for new ones: it stays because it needs cluster RBAC
  the agent does not have — see `adr/0048`.
- **Anything inside the e2e container deciding to end the pod.** PID 1
  outlives every child; pod lifetime belongs to `kill_env`, core's teardowns
  and the reconcile sweep — see `adr/0044`.
- **Hardcoding git commit identity.** Identity is configuration: repo pods
  commit as `FLEET_GIT_AUTHOR_NAME`/`FLEET_GIT_AUTHOR_EMAIL` set on the
  provisioner (`ukubi`, [`adr/0075`](adr/0075-github-app-identity-and-vault-credentials.md)
  §8, replacing `adr/0006`'s live `gh api user` lookup, which installation
  tokens refuse); a definition pod uses its reviewed file's `git.identity`
  — see `adr/0064`.
- **A declared-but-never-incremented metric.** A metric that renders as
  absent is indistinguishable from a broken feature, and shipping twenty of
  them is how the first attempt at the observability layer passed review.
  Every metric is incremented at a real call site, and verification means
  seeing a non-default value on a live `/metrics` endpoint — not that the
  code compiles — see `adr/0047`.
- **Granting `core` cluster RBAC to render something.** The topology view
  gets its cells from `sessions.pod_phase`, which `ReportPodEvents` already
  maintains; a picture is not a reason to break `adr/0020` point 1 — see
  `adr/0047`.
- **A page-load failure rendered as a blocking modal.** The mobile tab bar is
  the only way out of a view, so a modal over a failed page trapped the user
  entirely when the provisioner or object store was unreachable. Load errors go
  inline (`InlineError`) with a retry; modals are for decisions — see
  `adr/0042`.
- **Giving a new transcript entry kind the same weight as everything else.**
  The feed's five tiers are the whole point of the rewrite: a `$0.42 · 7 turns`
  line and the agent's prose reading identically is the failure it fixes. A new
  kind is placed in a tier — see `adr/0042`.
- **Duplicating feed, panel or decision rendering between desktop and mobile.**
  They share `SessionFeed`/`SessionPanels`/`DecisionInline`/`DecisionDock`,
  and the `bucketSessions`/`sessionLabel` helpers; the separate
  `SessionList`/`SessionDetail` and `MobileSessionList`/`MobileSessionDetail`
  components exist only for the `useMediaQuery` mount gate, which prevents two
  concurrent `StreamTranscript` subscriptions — see `adr/0042`.
- **Committing Discord/GitHub/Anthropic tokens** to this repo or any
  target repo, in code, manifests, or CI config.
- **A bespoke per-app Helm chart.** Always reuse
  `infra-bootstrap/gitops/platform/common-app-chart` — see `adr/0026`.
- **A bare streaming-watch RPC without a durable resume cursor for the
  transcript.** Pull/cursor reads only — see `adr/0013`
  (successor to the same message-loss concern `adr/0001` raised about
  Redis pub/sub, now against a gRPC/Postgres backend instead of Redis).
- **A hand-rolled `CREATE TABLE`/partial-schema test fixture, or a second
  copy of the schema anywhere outside `db/migrations/`.** This exact
  pattern caused two separate live incidents (a missing `guidance` column,
  then a missing `suggested_permission_mode` column that shipped
  undetected because the copy that mattered was never updated). Every
  integration test uses `core/internal/dbtest.NewPool(t)`, which applies
  the real `db/migrations/` via golang-migrate — see `adr/0030`.
- **An orchestration framework (Hermes, OpenClaw, or similar).** A single
  Agent SDK planning session, using real Claude Code skills
  (doubt-driven-development, architecture-interview) for structured
  review/elicitation instead of a second independent session or an
  external orchestrator — see `adr/0002` (superseded) and `adr/0017`.
  Scope: this governs how a session plans and reviews. A village foreman on
  Hermes that talks with the owner and starts fleet runs as an
  `AgentService` client is allowed (`adr/0089`); it
  also amends `adr/0084` §7 and `adr/0086` §1, §5 and §6.
- **A new passthrough RPC on `core` for a service that needs no `core`
  state** (named exception: `QueryMetrics` for egress-locked characters, `adr/0084` §6). If `core` would open no connection, write no row and resolve
  nothing, it does not belong in the path — add a `ServiceEndpoint` roster
  entry and a NetworkPolicy rule instead. This is the cost that produced
  `adr/0035`'s named exception; `adr/0045` removes the cost rather than the
  rule. A *field* passed through an existing response is fine — a *call*
  relayed through a new one is not.
- **Fleet-managed `infra-bootstrap` cluster ops.** That repo's own
  `CLAUDE.md` states a human runs kubespray/ansible/pigsty personally;
  this fleet does not touch that, full stop, until that decision is
  explicitly revisited in `infra-bootstrap` itself.

Don't propose any of these without an explicit greenlight from Mohammad,
even as a "better alternative" — each one was tried, considered, or hit a
live incident that's recorded in `adr/`.
