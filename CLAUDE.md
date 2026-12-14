# agent-fleet

Self-hosted fleet of Claude Code workers. One feature each, end to end (plan →
code → tests → docs). Driven from web console. Runs on `ukubi-cluster`.

**Canonical:** `agent-fleet/docs/ARCHITECTURE.md` = topology/features.
`agent-fleet/docs/DECISIONS.md` + `agent-fleet/docs/adr/` = decisions/rationale.
This file = condensed orientation only. Disagreement → those win.

Paths are repo-qualified (`agent-fleet/...`) because this repo is a submodule of
`infra-bootstrap` — bare `docs/` is ambiguous from the parent. Inline `adr/NNNN`
is shorthand for `agent-fleet/docs/adr/NNNN`.

`VISION.md` above all, subordinate to all: what fleet is *for*, which organism
principles structural vs still aspirational. Parent = `infra-bootstrap/VISION.md`.
Read it deciding *whether* to build. Read others deciding *what*.

Submoduled into `infra-bootstrap` (Forgejo, GitHub push mirror)
at `agent-fleet/`. That repo owns cluster (k8s, ArgoCD, ingress, secrets backend);
this one owns fleet source + deploy config.

**Stale-doc warning.** `adr/0019`–`0021`: `fleet-core`→`core`, `e2e-provisioner`→
`provisioner`, new `sidecar`, rewritten single-shot `worker/`. `adr/0029`: session
(not task) = durable unit; pod = ephemeral compute attached on demand ("warm");
`canUseTool` reproduces SDK's own permission tiers. `adr/0048` (v3.0.0) made rename
literal + deleted a lot: `tasks`→`sessions` on wire and in schema, no queue/lease/
retry/status, no worktrees (PVC per session), no sandbox pod. Supersedes eight ADRs.
**Anything here or in `docs/` describing queue, status enum, worktree or e2e sandbox
is stale → check code.**

## Tech stack

| Layer | Tool |
|---|---|
| Runtime (`worker/` only) | Bun (`oven/bun:1-slim`), TS, no build step — Bun runs `.ts` direct. Only JS runtime left; only process hosting Agent SDK |
| Worker agent runtime | `@anthropic-ai/claude-agent-sdk` `query()`, **streaming-input mode** (not `claude -p`, not plain-string). One session spans plan+impl. Starts `"auto"` mode (`adr/0021`/`0029`/`0061`). Model: the session's pick, else `CLAUDE_MODEL`, else Claude Code's default (`adr/0077`). The operator override is set: `CLAUDE_MODEL=claude-opus-5-5` in `k8s/provisioner/deployment.yaml` (kept deliberately) |
| Runtime (`core/`, `provisioner/`, `sidecar/`) | Go, `go.work`, `golangci-lint` |
| Auth | **authentik OIDC terminated inside `core`** (`adr/0056`) — `go-oidc`/`oauth2`, state+nonce+PKCE, `__Host-` signed cookie, `platform-admins` required for the console, audience groups admitted to `AgentService` only (`adr/0066` §2), fail-closed startup. NOT Traefik forwardAuth: that gates ingress, can't see pod-network caller → `#200`. `CoreService` (9090) authenticates separately via session's `lease_id` (`adr/0057`). e2e previews DO use forwardAuth — no fleet code in their path |
| Discord | `discordgo` (Go, `core/`) — **outbound only**. Posts when session needs human, links dashboard. Slash commands/threads/replies gone (`adr/0048`): Discord has no authz model → anyone in channel could approve a Bash |
| Coordination | Postgres `transcript` (was `planning_transcript`). Pull/cursor via `core` gRPC `CoreService`. Idempotency-keyed dedup, not pub/sub (`adr/0013`/`0020`) |
| MCP | `mark3labs/mcp-go` HTTP (Go, `sidecar/`) — one per worker pod, agent dials `localhost`. Local only, bar `ukubi-realm` (`adr/0083` amendment): sandbox merged into worker pod (`adr/0048` §6) → no other MCP crosses pod boundary |
| gRPC/proto | `buf`-managed `proto/`. Only inter-process protocol: `CoreService` (core serves on 9090; sidecar+provisioner call), `ProvisionerService` (provisioner serves; only core calls), `DashboardService` ConnectRPC (`core` ↔ `dashboard/`, `connect-go`/`connect-web`, `adr/0015`), `AgentService` ConnectRPC (core serves: members on 8080, registered clients on 9091; `adr/0066`, `core/internal/agentsvc`), `ExecutorService` (thot-executor serves, read-only; only the `kubectl` shim in cluster-access pods calls, `adr/0037`, `adr/0086` §3) |
| k8s client | `client-go` (`provisioner/` — only component with cluster RBAC; a `cluster.read` definition pod's sidecar and every non-definition pod's worker hold the read-only `fleet-read` token (a session holding C gets `fleet-agent`: the same plus edit in `fleet-sandbox`), ADR-0084 §6, ADR-0091 steps 11a/11b) |
| DB | `jackc/pgx/v5` (`core/` only — **sole** `AGENTFLEET_DB_*` holder, `adr/0020` pt1). worker/sidecar/provisioner hold zero DB creds |
| Deploy | Docker per component. `core` = two-source ArgoCD app (chart from `infra-bootstrap`, values `k8s/core.yaml`). `provisioner` = standalone plain manifests (`k8s/provisioner/`, RBAC `common-app-chart` can't express), wrapped by a one-template `Chart.yaml` (renders them verbatim) only so ArgoCD can layer the `deploy` branch's image pins over them |
| CI/CD | Forgejo Actions on the shared ukubi-ci workflows (release.yml v0.11.1, images.yml v0.18.0): `docker.yml` (tests, then `release.yml` tags the commit, then one `images.yml` (v0.18.0) call builds all seven images (core, migration, executor, foreman, provisioner, worker, sidecar) in one job on the `ukubi-build` runner, every release, no PR image build; one pin commit carries every pin but executor's to the `deploy` branch, never `main`), `ci.yml` (the whole PR gate in one job, only the lanes the diff touches: lint/test per Go module, buf lint/breaking/drift, Biome over every JS/TS package, bun tests, hadolint, trailers, docs guards). **Images build on the `build-runner` LXC via `buildah` → in-cluster Zot `registry.bnei.lan:5000`, not Docker Hub** |

## Directory map

| Path | What |
|---|---|
| `docs/ARCHITECTURE.md` | Canonical topology + features (the WHAT) |
| `docs/DECISIONS.md` | Canonical settled decisions, forbidden patterns (the WHY, short) |
| `docs/adr/` | One ADR per real decision |
| `docs/verification-traps.md` | Full account of every silent-failure trap. One-liners below |
| `core/` | Go, one binary. Discord notify, `CoreService` gRPC, transcript coordination, Loki/Prometheus queries, dashboard ConnectRPC API, `AgentService` (`internal/agentsvc`, `adr/0066`), bridge consumer (`internal/dispatch`, `adr/0071`), `PublishEvent`, session announcements (`internal/announce` + `internal/bridgeclient`, `adr/0078`), static SPA + island bundles. **No cluster RBAC.** Sole Postgres-cred holder. No queue (`adr/0048`): the bridge holds delivery and retry; a message or a dispatched event provisions. 60s reconcile (`internal/sessions/reconcile.go`) writes `pod_phase` from what k8s reports → stop-grace/startup-stall/idle/retention sweeps run off it |
| `provisioner/` | Go. **Only** component with cluster RBAC over fleet namespace. Owns pod creation + git lifecycle. **No worktrees** (`adr/0048` §5): PVC per session holding real clone; shared PVC keeps read-only repo cache + per-session `claude-home`. Zero DB creds — k8s is its source of truth. Names the read-only `fleet-read` ServiceAccount for a `cluster.read` definition pod, token in the sidecar only (`adr/0084` §6), and for every non-definition pod, token in the worker for plain `kubectl` (`adr/0091` step 11a); `fleet-agent` instead when the session's set holds C (step 11b) |
| `sidecar/` | Go. Second container in every worker pod. Local MCP server (agent-facing) + local HTTP/JSON API (wrapper-facing, incl. human-message SSE feed) + telemetry loop. All funneled through one outbound gRPC to `core` |
| `dashboard/` | React + Vite + TS + Tailwind/DaisyUI SPA. ConnectRPC client, built into `core` binary — never deployed alone. Console rewrite (`adr/0042`): 5 full-width views (sessions, schedules — was audits —, files, observability, settings) + detail replacing list; observability = live topology + PromQL explorer (`adr/0047`); decisions answerable **from the list**; 5-tier feed + one 3-way DENSITY control; one pinned `DecisionDock` both form factors (`adr/0043` — desktop spine gone, `DENSITY → decisions` is zoom-out); 2 themes. PWA SW caches **no** fleet state (cached session list → someone answers a resolved decision). URL state `?view=`/`?session=`; pre-rename `?task=` still read. Shared both form factors: `SessionFeed`/`SessionPanels`/`DecisionInline`/`DecisionDock`, `bucketSessions`, `sessionLabel` — put anything both need there. `MermaidDiagram` `React.lazy` deliberately: biggest thing shipped, almost nothing renders a diagram |
| `worker/` | Claude Code worker (TS/Bun; `src/session.ts`, was `planning.ts`). **Single-shot**: one pod per warm, one streaming-input session spanning plan+impl (resumable via `RESUME_SESSION_ID`), then exits. Talks only to own pod's `localhost` sidecar. A standing character's worker (`adr/0084` §4) runs one SDK session per thread, one running at a time, each resumed from its own cursor. Core rolls an idle character's pod onto a new release by itself (`adr/0084` A12, `FLEET_AUTO_ROLL_CHARACTERS=off` stops it) |
| `foreman/`, `foremen/` | Village foremen on Hermes (`adr/0089`): image (`foreman/Dockerfile`, pinned Hermes digest), entrypoint, shared profile config (tool allow-list, no shell), the stdio `fleet` MCP bridge (`Invoke` path), and one `foremen/<village>/SOUL.md` per village. Deployed from `k8s/foreman/` |
| `islands/` | Svelte 5 custom elements (`<fleet-agent>`) for other apps' pages (`adr/0068`). Built into `core` (`core/internal/islands`), served at `/islands/`; calls `AgentService` only, with the fleet cookie, from `embed.origins` hosts |
| `executor/` | Go. thot-executor (**read-only**: validates every call, RBAC read-only) + `kubectl-shim`, installed into a cluster-access session as `kubectl`, + the remediation executor (`cmd/remediation`, `adr/0086` §3: pulls one approved `remediations` row by id, runs only catalogue actions with its own ServiceAccount). The two are the fleet's **only** processes holding cluster RBAC for an agent (`adr/0037`) → a thot session stays an ordinary worker pod with zero k8s creds. Identity from a ServiceAccount in `infra-bootstrap` gitops, never named by the provisioner (the exception: `fleet-read` for `cluster.read` definition pods, `adr/0084` §6, and for non-definition pods, `adr/0091` step 11a) |
| `definitions/` | Defined agents (`adr/0062`; clients: `bridge`, `foreman`, `ukubi-game`, and `mac`, the owner's Mac Claude Code session driving `worker-ukubi-game` through `Open`/`Invoke`, no gate answers, `adr/0066`): `<name>.yaml` (`AgentDefinition`) + `clients/<name>.yaml` (`AgentClient`). Validated in CI by `core/internal/definitions/repo_test.go`; read by the provisioner **at its release tag** (`FLEET_DEFINITIONS_REF` overrides) and synced by core into `agent_definitions` |
| `packs/` | Reviewed context packs (`adr/0063`): `packs/fleet` (every pod) and `packs/repo` (repo sessions), `PACK.md` + `skills/`. Read by the provisioner at its release tag; core renders them, with live packs from Postgres, into each session's read-only `/genome` |
| `fleet-shared/` | Git-tracked source of every repo pod's shared Claude Code context: `settings.json`, `skills/`, `CLAUDE.md` (the last two moving to `packs/`, `adr/0063` Decision 8, not yet removed). Provisioner clones; `SyncFleetShared` lays it into each session's `claude-home` (`adr/0032`). `"user"` half of `settingSources`; `"project"` half = target repo's own `CLAUDE.md`/`.claude/skills/`. What stops that repo's `permissions.allow` widening fleet authority is **not here** — it is `FLEET_ASK_RULES` in `worker/src/session.ts`, injected per-session via SDK `settings` (`adr/0052`, moving `adr/0049`'s `permissions.ask` out of this file). What an ask *means* is decided in `canUseTool`, not the rule: in `auto`, worker answers all but `sudo` (`adr/0053`) |
| `proto/` | buf-managed schema: `CoreService`, `ProvisionerService`, `DashboardService`, `AgentService`, `ExecutorService`. Go codegen (`proto/gen/go`) for core/provisioner/sidecar/executor; TS (`dashboard/src/gen`) for the dashboard and islands. The worker has none: it speaks HTTP/JSON to its sidecar |
| `db/migrations/` | Sole source of truth for every table in `agentfleetdb` (`sessions`, `transcript`, `repos`, `proposals`, `knowledge_journal`, definitions, packs, grants, …). golang-migrate (`adr/0030`) |
| `local/kind/` | Disposable kind cluster `/kind-local` stands up to exercise real pod dispatch off `ukubi-cluster` |
| `migration/` | Image applying `db/migrations/` (`FROM migrate/migrate`). Runs as `k8s/core.yaml` `hooks.migrate` PreSync job, not part of `core` |
| `k8s/` | `core.yaml` (Helm values, `common-app-chart`) + `provisioner/` (plain manifests: Deployment/Service/SA/Role/InfisicalSecret/PVC). `provisioner/networkpolicy.yaml` and a `core.yaml` `extraManifests` entry are the ingress fences for the provisioner and core (`adr/0069` §3); nothing else in `agent-fleet` is selected |

## Locked decisions

Condensed. Full detail + rationale in `agent-fleet/docs/DECISIONS.md` + `docs/adr/`.

- Session coordination = durable Postgres `transcript`, read via pull/cursor API.
  Never bare streaming-watch RPC without resume cursor — dropped message during
  live permission decision is unrecoverable (`adr/0013`, successor to the
  Redis-list-over-pubsub decision).
- No orchestration framework (Hermes/OpenClaw rejected) inside a session. Single Agent SDK session
  using real Claude Code skills (doubt-driven-development, architecture-interview)
  for review/elicitation, not a second session (`adr/0017`). Exception: village foremen run on
  Hermes as an `AgentService` client in front of the fleet (`adr/0089`).
- **One pod per warm, single-shot, spawned on demand by provisioner.** Not one
  persistent pod per repo, not tied to session lifetime. Pod = ephemeral compute
  attached on demand (Warm, or fresh dispatch), torn down on Stop or idle timeout,
  resumable via saved `session_id` (`adr/0029`). Fleet-wide concurrency (cap 5 =
  max warm pods), not one-session-per-repo. Isolation = **PVC per session** holding
  real clone — not a worktree, not a dir in a shared writable volume (`adr/0048` §4/§5).
- **Postgres access fully centralized in `core`.** No other component ever holds
  `AGENTFLEET_DB_*` (`adr/0020` pt1).
- **`core` commands, provisioner executes — never reverse** (`adr/0020` pt2).
  Nothing to claim: queue is gone.
- **Hub-and-spoke for lifecycle: nothing commands provisioner except `core`.**
  Pod create/teardown routes agent → sidecar → core → provisioner (`adr/0020` pt4).
- **MCP is local** (`adr/0048` §6), with one exception: `ukubi-realm` (`https://realm.bnei.dev/mcp`),
  on write-vault repo and role pods, token injected by the vault (`adr/0083` amendment 2026-12-14).
  Sandbox merged into worker pod → no MCP crosses a pod boundary otherwise; provisioner speaks no MCP.
  gRPC remains the only inter-component protocol.
- **No prospective Write/Edit gate — `canUseTool` reproduces the SDK's own live prompt**
  (`adr/0029`, superseding `adr/0021`). Sessions start `"auto"` (`adr/0061`; worker fallback stays `"default"`); the SDK's
  `permissionMode` decides when `canUseTool` fires; it asks a human and waits `DECISION_WAIT_MS`
  (45s), then denies "pending" and the decision parks (`adr/0082` §5, new workers only). Never
  inferred from silence or round completion — a decision is always a real structured
  `RespondToPermission` or `SetPermissionMode`. `/approve` gone.
- **Gate is `canUseTool`, not a rule list the SDK re-interprets** (`adr/0053`). Two
  answers are the fleet's own and never reach a human: its **own** MCP tools
  (`mcp__agent-fleet-sidecar__*`, `mcp__playwright__*`) always allowed — else the agent
  needs permission before it can *ask* for permission, which is what shipped — and in
  `auto`, everything except `Bash` running `sudo`. `allowedTools` still lists the MCP
  tools but nothing depends on it. `bypassPermissions` deleted: bought only `sudo`
  over `auto`, charged a launch profile for them.
- **No sandbox** (`adr/0048` §6, superseding `adr/0039`/`0044`/`0045`). Builds, tests and
  installs run in the worker pod's own `Bash`, gated by `canUseTool`. `run_command`,
  `request_e2e_env`, `kill_env` deleted. Three ADRs went into repairing a second pod whose
  whole purpose was letting **one tool** skip a prompt; the fix was deleting the pod.
- **Defined agents: reviewed files, effective-spec ceiling, `(name, sha)` pin** (`adr/0062`).
  A definition only narrows the fleet ceiling (`core/internal/definitions/load.go`): modes
  `auto`/`default`/`plan` only, where `auto` is the fleet's (the worker runs the SDK in `default`
  so every non-auto-safe call reaches `canUseTool`, `adr/0076`); `acceptEdits`/`bypassPermissions`/
  `dontAsk` are rejected. Its session's repo/model/mode come from the version at the synced
  commit (invalid HEAD = fail closed, never an older row); the mode is the definition's
  `mode.default`, written explicitly.
  Pinned sha ≠ current → warm refused. Pool `MAX_DEFINITION_SESSIONS` sits **inside**
  `MAX_IN_FLIGHT_TASKS` (must be `<`; a broken relation warns and falls back to the defaults, inner pools off), checked in `ReserveSlot` only
  (a create provisions nothing; the insert + reserve tx is P4's `Open`). Mode guard lives in
  `sessions.Store.SetPermissionMode` (both callers). Sync rides `sessions.Loop`, no second
  scheduler.
- **A definition pod is narrower, and only a profile-aware core can lease one** (`adr/0064`).
  No `LEASE_ID`/`GH_TOKEN` in its worker, its repo's subPath of the cache only, a clone that
  never contacts the remote (`EnsureRepoFetched` is load-bearing), identity from the file's
  `git.identity`, no fleet-shared sync, default image only, and `FLEET_DEFINITION` makes the
  worker refuse Claude Code's own cross-session channel (`adr/0060` amended). The worker bounds
  its tool surface (`adr/0067` §4, `worker/src/session.ts`): `settingSources: ["user"]`, so the
  repo's project allow rules are never read; `allowedTools` holds only the definition's
  `sidecarTools`; built-ins stop at a fixed ceiling; `tools.deny` sits in flag scope; every other
  call goes through `canUseTool` (`definitionDecision`: in `auto` it allows all but `sudo` like a repo session, `adr/0076` amended 2026-12-08; in `default`/`plan` only `tools.allow` and grants run; island definitions keep the allow list for Bash). In auto the real boundary is the egress lock, the vault, the sidecar grants and the built-in ceiling; path checks cover Edit/Write only, and only sudo ask. The sidecar's `tools/list` is narrowed to the same `sidecarTools` (`mcpserver.grantFilter`, from the
  session's spec): an ungranted tool is neither listed nor callable at the sidecar, and core and `canUseTool` still decide every call.
- **A definition pod holds no real secret** (`adr/0065`). Credentials live in Agent Vault
  (infra-bootstrap ADR-0061); the **provisioner is its only client** (member agent token in
  Infisical project `agent-vault` `/agent-vault`, mounted, never in core) and reconciles each valid
  definition's vault from git (core pushes key names via `ReconcileVaults` every sync; removed
  services and absent vaults are emptied; `unmatched_host_policy=deny`), inline again at warm.
  One `av_sess_` per warm (TTL 12h lifetime cap +60s = `activeDeadlineSeconds`+60s), revoked on every
  teardown path; `limits.timeout` is the session's idle timeout (core's idle sweep). Worker gets placeholder
  `CLAUDE_CODE_OAUTH_TOKEN`/`GH_TOKEN`, proxy + CA env, `ndots:1`; a `CiliumNetworkPolicy`
  (`k8s/provisioner/definition-egress.yaml`) allows only the vault proxy, core :9090 and DNS for
  both. A warm is refused without `vault_token_applied`, and `repos.url` must be the one GitHub
  repo the credentials name. `credentials.egress` (only `proxy.golang.org`, `sum.golang.org`, `registry.npmjs.org` and the name `forge-npm`, validated in code; `forge-npm` is the forge host's `/api/packages/MohammadBnei/npm/*` path, read-only because no token goes there) opens a host with no credential, a passthrough vault service so `go test` and `bun install` can fetch packages (`adr/0065` amendment 2026-12-08). `git.mode: push` pushes; pr mode holds no forge credential: a standing agent reads the forge only through `forge_list`/`forge_read`/`forge_ci`/`forge_comment`, which withhold every untrusted author's prose (`adr/0065` amendment 2026-12-08).
  A warm is torn down unless the create answers `definition_profile_applied` (older
  provisioner or rollout overlap). A definition lease lives in `profile_lease_id`, never
  `lease_id`, so an older core can neither mint nor verify one, and it counts only while
  `pod_phase` is live, since an older core's teardown cannot clear it.
- **A repo pod holds no real secret either** (`adr/0075` §7). Its owner's vault
  (`owner-<login>`, reserved prefix, skipped by `Prune`) maps all of `github.com:443` and
  `api.github.com:443` to an installation-wide App token (never `workflows`) and
  `api.anthropic.com:443` to the model token, and on a write pod `realm.bnei.dev:443/mcp` to the realm bearer `UKUBI_REALM_MCP_TOKEN_FLEET` (`adr/0083` amendment; the read twin gets none); every other host passes through. Egress stays
  open, and the worker's `HTTPS_PROXY` is the sidecar's egress router (`127.0.0.1:9093`): only
  those four hosts go to the vault, with the token the sidecar alone holds; the rest goes
  direct (so h2/gRPC work). `NO_PROXY` covers the cluster, the LAN and `.bnei.lan` (not `.bnei.dev`: `git.bnei.dev` must reach the vault), and the CA vars name
  `bundle.pem` (system roots + vault root). Same 12h cap, per-warm token, revoke paths and
  local-only clone as a definition pod; commits as `FLEET_GIT_AUTHOR_*` (`ukubi`). The
  provisioner refreshes owner vaults on its own 5-min tick. Golden test pins the Job.
- **Session with no message has no pod — that is the human gate** (`adr/0048` §1).
  Amended by `adr/0062`: the provisioning message comes from an audience member, a
  registered client, or an allowlisted actor's event via a registered client (P1:
  platform-admins only, so unchanged in practice).
  `CreateSession` writes a row, nothing else; first message provisions. Ordering is
  **warm-then-append, never reverse**: `resumeFromSeq` = `LatestSeq` at dispatch, so a
  message appended before the pod exists lands below its cursor and is never
  delivered. `PostMessage`/`OpenFromProposal`/`PromptSession` all carry the comment —
  copy it, don't re-derive. Warm + append is one critical section per session:
  callers go through `dashboard.Server.WarmForAppend` and append before its
  `release`, so concurrent sends land in arrival order with one `CreateWorkerPod`
  (in-process lock — assumes core's single replica, `core/internal/dashboard/sendlock.go`).
- **Dashboard is a console; the list answers decisions** (`adr/0042`). Blocked session
  renders its pending permission/question inline, answerable without opening it.
  A parked decision never stalls the session: the answer reaches the agent as a message. Five feed tiers stay visually distinct; a new
  entry kind belongs in a tier, not a uniform grey log line. Anything both form factors
  show goes in shared components.
- **Console gate lives in `core`, not at ingress** (`adr/0056`). `fleet.bnei.dev` has
  exactly one lock now — `basic-admin-auth` gone — and the IngressRoute matches on host
  with no path constraint, so **a new exempt path is a new public endpoint**. Unset OIDC
  config → core refuses to start. `FLEET_AUTH_DISABLED=1` = explicit local-stack opt-out.
- **Nothing on `CoreService` is callable without the session's `lease_id`** (`adr/0057`).
  Authorization is an explicit per-method table — a field-name rule is wrong on
  `PromptSession`, `SaveAgentSessionId` and `GetSession`, each time in the direction that
  grants authority. A method in no table fails closed. A **definition** lease additionally
  passes only `definitionMethods` (`adr/0064`: no `Expose`, peers, journal, files, Loki).
  `PublishEvent` goes the other way: only a definition whose pinned spec grants
  `publish_event` may call it, never with the provisioner token (`adr/0078` §8), and
  nobody can `PromptSession` into one. `DraftCard` is the same: only a definition whose
  pinned spec grants `draft_card`, and `SendMessage` refuses a `card` entry (`adr/0082` §6). `SubmitReview` too:
  only `submit_review`, only on the session's own `forge/<owner>/<repo>/pr/<n>` thread, and core
  hands it to the provisioner's `PostReview`, which posts the review and the `agent-review` status
  (`adr/0082` §9). A standing character's reach (`adr/0084` §6) is granted the same way: `spawn_worker`
  (only `spawns.allow`, T1, under the principal `standing:<name>`, in the definition pool and the
  character's `limits.spawns.concurrent` sub-pool), `wait_for_result` (its own runs), `open_issue` (only
  `owns.repos`, via the provisioner's `CreateIssue`), `list_responder_cards` (typed fields) and `view_logs`
  (only `cluster.logNamespaces`). `query_metrics` (tagged B) is `CoreService.QueryMetrics`, a read-only PromQL
  instant or range query over core's `promclient`, range at most 24h, step at least 15s and at most 500 points per
  series (these bound the arguments only; the cost ceiling is core's 10s timeout, a 3MB response cap and Prometheus' own limits): the named exception to "no passthrough RPC", because the egress lock blocks the pod from Prometheus. `speak` (`adr/0084` §7, tagged C) sends a line to the owner's browser through
  `AgentService.WatchSpeech`, live only: no bridge, no transcript, no wake, 20 lines per turn. `run_code` (`adr/0090`) runs a Starlark script in the sidecar that calls every sidecar tool the session is granted (not `AskUserQuestion`, itself, or the plan-mode-asking `PLAN_MODE_STILL_ASKS` tools, `mcpserver.notInScript`) through their own handlers and grants, tagged read or effect in `mcpserver.scriptTools`, at most 10 effect calls a run; plus `bash`/`read`/`write`/`edit`/`grep`/`glob`, which the sidecar only relays (local API `script-calls`): the worker decides with `scriptDecision` (= `fleetDecision`, the function `canUseTool` uses, plus `tools.deny`/project deny rules; an ask becomes a "needs approval" refusal; the relay is unauthenticated loopback, so no gate decision depends on its answers) and runs them itself (`adr/0048` §6 holds); plus `llm_query` on the gateway route; granted through `sidecarTools`, every tool a repo session sees. The owner's way
  back is `AgentService.PostToCharacter` (T0, an admin from the console or an admin origin). The rest of the owner's character API (`ListCharacters`/`WatchCharacters`, `StartCharacter`/`StopCharacter` (the console's own Start and Stop, resumable), `ReadCharacterThread`/`WatchCharacterThread`/`CloseCharacterThread` (a close parks)) is owner-only on the same terms: each is in the authz table and `surfaceCalls` (`adr/0084` amendment). Every lease caller authors `SendMessage` as
  `agent`/`worker` only: the worker obeys `human`/`session` entries.
- **`X-authentik-*` headers never read.** Pod-network caller can forge one → authz gap
  becomes impersonation. core verifies its own ID token instead.
- Every result = PR. Exceptions (`adr/0065`): a definition in `git.mode: push` pushes to its
  `git.branch`; one in pr mode holds no push credential (PRs through the tool surface in P4); one
  in `git.mode: none` (a reviewer) holds a read-only token and writes only through `submit_review`.
- One PVC per session — never a shared writable checkout across concurrent sessions.
  Fleet creates no branches either: agent runs its own `git checkout -b` (`adr/0048` §5).
- Git commit identity is config, not code (`adr/0075` §8): repo pods commit as
  `FLEET_GIT_AUTHOR_NAME`/`FLEET_GIT_AUTHOR_EMAIL` (`ukubi <ukubi@bnei.dev>`, set on the
  provisioner); a definition pod as its reviewed file's `git.identity` (`adr/0064`). Both
  reach the worker as `GIT_AUTHOR_*`/`GIT_COMMITTER_*`. No `gh api user`: `/user` refuses
  installation tokens. The forge identities are the Forgejo bot users `ukubi-fleet` and
  `ukubi-review` (`FORGE=forgejo`, `k8s/provisioner/deployment.yaml`); the GitHub App
  `ukubi-fleet` stays wired only as the `FORGE=github` rollback.
- Claude Code auths via subscription OAuth (`CLAUDE_CODE_OAUTH_TOKEN`), not a metered API
  key. No cost cap by design. Exception: a non-Claude model runs through llm-gateway on a
  budget-bounded key held by the sidecar (`adr/0088`).
- Secrets only via Infisical (project `agent-fleet-nygh`). Never committed.

## Forbidden patterns

Quick check. Full list + reasons in `agent-fleet/docs/DECISIONS.md`.

Written plainly on purpose — every line here is a thing that has gone wrong, or would
go wrong, and a fragment that gets misread is worse than a few extra words.

- A shared writable repo volume across sessions.
- Inferring a permission decision from silence.
- Appending a message before the pod that must read it exists.
- Sending a human's instruction as `description` — the agent never reads that column.
- Hardcoded git commit identity (a definition file's `git.identity` is reviewed config, not code: `adr/0064`).
- Committing Discord, GitHub or Anthropic tokens.
- A bespoke per-app Helm chart — reuse `infra-bootstrap/gitops/platform/common-app-chart`.
- Any component other than `core` holding `AGENTFLEET_DB_*` credentials.
- A worker or sidecar *commanding* the provisioner directly — pod lifecycle must route
  through `core`.
- A second pod so that one tool can skip a permission prompt (`docs/adr/0048` §6).
- Reintroducing a status enum, a queue, a lease-renewal heartbeat, or a retry counter
  (`docs/adr/0048` §2).
- Fleet-managed `infra-bootstrap` cluster or host ops (terraform, Talos, Proxmox). That is
  the parent repo's own `CLAUDE.md` boundary, and it is blocked here too.

## Current targets

With `FORGE=forgejo` (the deployed setting, `k8s/provisioner/deployment.yaml`) the repo list is
the Forgejo repos the bot user `ukubi-fleet` collaborates on (write since 2026-12-07, `adr/0086`; default-branch protection is the boundary), under the owners in
`FORGEJO_OWNERS` (provisioner default `MohammadBnei`). Core projects them into the `repos`
table each minute, and overrides (name, base branch, image, cluster access) come only from
infra-bootstrap's `gitops/bootstrap/fleet-repo-overrides.yaml`. The console writes one field,
`active` (Settings → Repos): access = what the fleet can reach, active = what it uses. An
inactive repo starts no new session; open ones keep working. No per-repo Deployment/PVC.
`FORGE=github` (the App's allowlisted installations, `adr/0074`, `adr/0075` §4) is the
rollback path. Onboarding steps: `/fleet-ops`.

## Verification traps

Green CI necessary, not sufficient. Every one below was **silent** — check passed, or
wasn't run, or measured wrong thing. Full account, with what guards each:
**`agent-fleet/docs/verification-traps.md`**. Read that before trusting a green run on
deploy, CI, permission or pod-lifecycle paths.

- `tsc --noEmit` ≠ build. Real cmd `bun run build` (`tsc -b && vite build`).
- PR build never pushes an image. Check registry, not CI. Only last 3 tags + `latest` kept.
- `kubectl apply --dry-run=server` creates no pod. ArgoCD `Synced`+`Degraded` = the tell.
- Unset CI secret = empty string, not error. Non-secret CI needs → `env:`, not `secrets:`.
- New component → wire into **every** CI path (an image job in `docker.yml` + a lane in
  `.github/scripts/ci-lanes.sh` and `ci.yml`, and codegen). Guard `core/internal/buildguard`, run `-count=1`.
- **Stacked PRs.** The forge merges by rebase (Forgejo API `{"Do":"rebase"}`). After merging a
  stack, `ls` the files the upper PR claimed to delete and retarget dependents before merging
  the one below: a PR diff will not show a change a stacked branch made and then undid.
- Bound port ≠ reachable service ≠ working capability. Verify the capability doing its job.
- Wide rename can swap two same-typed fields silently. Check call sites where old and new
  names now collide.
- `process.exitCode = 1` ≠ exit. Single-shot process → exit explicitly.
- Fleet wedges silently only after `MAX_IN_FLIGHT_TASKS` (default 5) live sessions. Test = run six, open a seventh.
- Nullable column → nullable scan or `COALESCE`. One NULL fails the whole query, not the row.
- Feature can be fully dead with every test green if nothing drives the UI. Run
  `/dashboard-e2e` after touching create, decision or warm paths.
- Config value can exist at every layer and reach nothing. Trace it to its consumer.
- Deleting a pod deletes its resource envelope; moved work keeps old limits. cgroup v2 OOM
  kills the whole container — no error line, logs just stop. Confirm via node `dmesg`.
- Terminal Job deleted on sight takes the evidence with it.
- `fsGroup` doesn't change a file's owner. Fake clientset never runs the script it asserts on.
- `MERGEABLE` ≠ compiles. Semantic collision gives no conflict signal. Build the merge
  result, not the branch.
- OIDC issuer compared byte-for-byte → normalising it is a change. Fails closed = outage.
- `fleet.bnei.dev` has one lock, IngressRoute matches host with no path constraint. **A new
  exempt path is a new public endpoint.**
- Core release whose definitions loader rejects a field old definition files still carry →
  provisioner reaches the cluster first (it serves the files at its tag), else one sync
  tick marks every definition invalid. See `docs/verification-traps.md`.

## Workflow rules

- All changes via feature branch + PR. No direct push to `main`.
- Secrets never committed; fetched from Infisical at run time.
- Conventional Commits — `docker.yml`'s `release` job (ukubi-ci `release.yml`) cuts the
  version tag from them on every push to `main`.
- Commits: no `Co-Authored-By` naming Claude or a model, no "Generated with" footer, no model
  ids. In pods `worker/git-hooks` (the `commit-msg` hook) rewrites the message: it strips every
  co-author, generated-with, `Claude-Session`, `Agent-Session` and `Agent-Definition` line, then adds
  `Co-Authored-By: ukubi-agent <noreply@bnei.dev>` (repo pods only), `Agent-Session: <id>` and,
  on a definition pod, `Agent-Definition: <name>@<sha>`. Agents add nothing themselves. Laptop
  and cloud sessions author as `ukubi-agent <noreply@bnei.dev>`; pods keep the `ukubi` /
  `git.identity` author above. CI enforces part of it: `ci.yml`'s trailers step (and `trailers.yml` on a PR text edit) scans every commit of a
  PR (message, author, committer) plus its title and body and refuses a Claude or Anthropic
  co-author or identity, a `Claude-Session` trailer, claude.ai/claude.com links, a
  generated-with footer and model names (`.github/scripts/check-trailers.py`, self-tested by
  `check_trailers_test.py`). The legacy `ukubi-claude-*` author is accepted for old history only.
- Merging: Forgejo API `POST /repos/{owner}/{repo}/pulls/{n}/merge` with `{"Do":"rebase"}` and the full head sha, after green CI and a fresh review (`packs/repo/skills/change-loop/SKILL.md` §4).
- `worker/`: `bun:test` for coordination logic cheap to mock (SDK streaming-input `query()`,
  sidecar local HTTP client). Runs in CI ahead of Docker build. Also `bun run typecheck`.
- `core/`, `provisioner/`, `sidecar/`: `go test`. Table-driven units, `client-go` fake
  clientset for manifest shape, `bufconn` for gRPC roundtrips, `testcontainers-go`
  integration tests (`-tags=integration`) against real Postgres. `golangci-lint` alongside.
- **Postgres schema's sole source of truth is `db/migrations/`.** A schema change is always
  a new numbered `.up.sql`/`.down.sql` pair applied via golang-migrate — never an edit to an
  existing migration, never a hand-rolled `CREATE TABLE` test fixture, never any other copy.
  Integration tests use `core/internal/dbtest.NewPool(t)`. CI-enforced by construction (one
  real source, not a diff-check) after two incidents where a hand-copied schema shipped
  missing a column (`adr/0030`).

## Skills

- `/fleet-ops` — onboard a target repo, walk release/deploy, inspect what's live.
- `/fleet-feature` — checklist for adding to `core/`/`provisioner/`/`sidecar/`/`worker/`
  (new CoreService method or MCP tool, AgentService method, transcript entry type, defined
  agent).
- `/fleet-debug` — diagnose stuck/failed session (session+journal state, worker/sidecar/
  provisioner logs, `transcript` table, known failure modes).
- `/dashboard-e2e` — minimal local stack (throwaway Postgres + stub provisioner + `core` +
  dashboard dev server) to Playwright-test the UI, then tear down. **Run after touching
  create, decision or warm paths** — see traps.
- `/kind-local` — disposable kind cluster running the real fleet, for the pod-dispatch path
  `/dashboard-e2e` fakes.
