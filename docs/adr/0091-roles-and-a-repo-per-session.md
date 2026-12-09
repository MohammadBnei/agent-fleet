# ADR-0091 — Fixed roles and a repo per session replace agent definitions

- **Status:** Proposed
- **Date:** 2026-12-09
- **Would supersede:** [ADR-0062](0062-defined-agents.md) (definition files, `extends`, the per-file ceiling).
- **Would amend:** [ADR-0065](0065-agent-vault-and-the-definition-egress-lock.md) (vault per role and repo, not per
  file; one egress list), [ADR-0066](0066-agent-service.md) and [ADR-0070](0070-headless-invoke.md) (a client lists
  roles, not definitions; `invokers` goes), [ADR-0084](0084-long-lived-agents.md) §6 (`spawns.allow` becomes a role
  rule), [ADR-0089](0089-hermes-foremen.md) §2 (the foreman starts `dev` sessions, not `worker-<village>`).
- **Keeps:** [ADR-0008](0008-unbounded-guardrail-defaults.md), [ADR-0067](0067-shared-and-private-sessions.md),
  [ADR-0086](0086-rule-of-two.md), [ADR-0088](0088-fleet-sessions-on-non-claude-models-through-llm-gateway.md),
  [ADR-0090](0090-code-mode.md).
- **Code read at:** `origin/main` `a5345b28`. Line numbers below are at that commit.

## Context

The owner, 2026-12-09: the definition system is "a second source of truth, not logical, and hard to reason about". And:
"Today, when I use Claude Code on my MacBook, I simply open a terminal and work on any repo. Why can't we simply have
this system, maybe flavored with fixed roles, in the fleet?"

What the definition system is today:

- **33 files.** `definitions/` holds 29 `AgentDefinition` files and 4 `AgentClient` files; `local/kind/definitions/`
  holds 4 more for the offline stack. Seventeen are `game-*` residents that differ only in `workspace.repo`, vault name
  and identity (for example `definitions/game-wird.yaml:7-14` against `definitions/game-ukubi-game.yaml:7-14`).
- **Copy per repo.** `worker-ukubi-game.yaml` and `worker-ukubi-ui.yaml` differ in the repo name, the invokers and the
  Go egress hosts; the other 36 lines of each spec, prompt included, are the same
  (`definitions/worker-ukubi-game.yaml:21-61`, `definitions/worker-ukubi-ui.yaml:20-60`).
- **`extends` replaces whole keys** (`core/internal/definitions/load.go:198-206`, ADR-0062 §1), so a child that sets
  `tools` silently drops the parent's `deny` (`definitions/workspace-base.yaml:1-3` says so).
- **Security knobs are spread over six fields:** `credentials.vault/services/egress`, `git.mode`, `tools.allow/deny`,
  `sidecarTools`, `cluster`, `trust` (`core/internal/definitions/spec.go:45-74`).
- **Some knobs no longer bind.**
  - In `auto`, a definition's `tools.allow` is skipped: `definitionDecision` allows every call except rm/sudo before
    it reads the list (`worker/src/session.ts:607-617`, ADR-0076 amendment 2026-12-08). Only an island's Bash still
    uses it.
  - `git.branch` is only checked non-empty (`load.go:614-616`, and the comment in
    `definitions/worker-ukubi-game.yaml:10`). Branch protection is the real rule.
  - `limits.maxTurns` is required 1-500 (`load.go:727-728`). It stopped two runs on ukubi-game #480 at 60 turns.
    agent-fleet #523 (open) makes it optional again, as ADR-0008 already says.
- **Per-repo vaults hold no per-repo secret on Forgejo.** Every push-mode definition's `GH_<VAULT>` key is the same
  `ukubi-fleet` write token: `forgejo.Client.Token` returns `FORGEJO_FLEET_WRITE_TOKEN` for any fleet repo
  (`provisioner/internal/forgejo/forgejo.go:161-171`), and the vault reconcile puts it under the definition's name
  (`provisioner/internal/vault/vault.go:389-410`). The model key is the shared `CLAUDE_CODE_OAUTH_TOKEN` in every file.
  What a per-definition vault adds is a path prefix: one repo's git and API paths.
- **"Onboarded" already means "the bot collaborates on it".** The repo list is every repo `ukubi-fleet` collaborates on
  under an allowlisted owner (`forgejo.go:105-141`); image and cluster access come from infra-bootstrap's overrides
  file (`core/internal/repos/sync.go:34-44`). No agent-fleet file onboards a repo.

Why the Mac works without any of this: the owner is at the keyboard. He starts the work, answers the prompts, chooses
what to read and holds his own credentials. The fleet runs unattended. The foreman, the game and events start its
sessions, and it reads issue and PR text written by others. Definitions exist to stand in for "the owner at the
keyboard". Three walls do that job, and they are the only ones this ADR keeps.

## Decision

### 1. Three walls

1. **Identity per role.** A role is one forge bot (or one bot token) and the forge's rights for it are the bound.
   Forgejo branch protection keeps each default branch for the owner: push and merge whitelist the owner, no force
   push (ADR-0086, amendment 2026-12-07). The fleet never holds a credential wider than the role's bot.
2. **A network fence.** A role session reaches the model route, the forge and its role's package registries, nothing
   else.
   The fence is today's egress lock (`k8s/provisioner/definition-egress.yaml:14-68`: vault proxy, core `:9090`,
   llm-gateway, DNS for those names) plus the vault's `unmatched_host_policy=deny` with passthrough services for the
   registries (deny policy set at `provisioner/internal/vault/vault.go:531` and `:599-605`; passthrough hosts at `:198-200`; ADR-0065 amendment 2026-12-08). The registry list is per
   role (§4).
3. **One policy in core.** The worker's fleet `auto`: every call runs except rm and sudo, which ask a human
   (`fleetDecision`, `worker/src/session.ts:665-681`; `scriptDecision` for `run_code`, `session.ts:755-791`), plus
   the path checks that keep Edit and Write out of `.git/` and `.claude/` (`session.ts:595-600`), the built-in ceiling
   (`DEFINITION_TOOL_CEILING`, `session.ts:422-430`: no WebFetch, WebSearch or Task). A fixed deny list per role
   (`settings.permissions.deny`, every mode, `session.ts:2010-2016`) is defense in depth, not a wall: in `auto`, Bash
   runs anything but rm and sudo, so `sed -i` gets past an `Edit` deny. The bound for a read-only role is that it holds
   no write credential. On top, ADR-0086's
   rule of two, enforced in core per method (§2 there), and the foreman rule (ADR-0089 §2 and §5: a foreman holds B and
   C, never answers its workers' gates).

Nothing else is a security boundary. Turn caps, per-file tool allow lists and branch-name patterns are not.

### 2. Fixed roles, in code

Roles live in Go in core (a `roles` package next to `sessions`), reviewed and released with the code that enforces
them. No YAML.

| Role | Forge identity and rights | Git | Sidecar tools | Fixed deny list | Trust |
|---|---|---|---|---|---|
| `owner` | the owner vault narrowed to the session's repo (today: every owner repo, `vault.go:445-503`) | anything the owner asks | the repo session's set, as today | none beyond the fleet's | B·C, T0 only. Console only, any repo, cluster-access repos allowed (`kubectl` shim), open egress until decision 3. This is today's console repo session, named. |
| `dev` | `ukubi-fleet` write token, on the session's repo only (§4) | push a feature branch and open a PR with `tea`; on the 13 repos where the bot is read, AGit (`git push origin HEAD:refs/for/<base>/<topic>`, `provisioner/internal/forgejo/forgejo.go:236-240`, `:315`) | `AskUserQuestion`, `set_session_meta`, `run_code` (today's `worker-ukubi-game` has only `AskUserQuestion`; nothing more until a decision adds it) | `.git/`, `.claude/` edits | B·C; never triggered by untrusted input |
| `reviewer` | `ukubi-review` for the review, `ukubi-fleet` read token for git | fetch only (`git.mode none` today) | `submit_review`, `publish_event` | `Edit`, `Write`, `Bash(git push:*)` | B·C, or A·B when an untrusted event wakes it |
| `resident` | none: the model key only | the local clone, no remote | `AskUserQuestion` | `Edit`, `Write`, `Bash(git push:*)` | B·C; reached only through the game client |
| `ops` | none on git; typed forge tools through the provisioner (`forge_list/read/comment/ci`, ADR-0065 amendment 2026-12-08) | no remote | `AskUserQuestion`, `kubectl_read`, `view_logs`, `query_metrics`, `list_responder_cards`, `open_issue`, `memory_write`, `speak`, `spawn_worker`, `wait_for_result`, `set_session_meta`, `draft_card`, `run_code` | `Bash(git push:*)` | B·C; never woken by untrusted input (ops-lead) |
| `responder` | none: the model key only | no remote | `AskUserQuestion`, `kubectl_read`, `view_logs`, `query_metrics` | `Edit`, `Write`, `Bash(git push:*)` | A·B; single-shot; no registry passthrough (alert-responder) |
| `foreman` | none: it is a client, not a pod (ADR-0089 §2) | none | n/a; it may start `dev` and `reviewer` sessions only, with `answers: none` | n/a | B·C (ADR-0089 §5) |

`resident` exists so the game's buildings can explain a repo without a forge token: with `reviewer` instead, a player
could steer the bot into posting an approve status through `submit_review`. `ops` and `responder` are split so a
role's power never depends on what woke it: `ops` is never woken untrusted, `responder` is always treated as woken
untrusted.

`dev` lands work two ways, and its role prompt says both: on a repo where the bot is write, it pushes a feature branch
and opens a PR with `tea`; on a repo where the bot is read (the 13 with a `deploy` branch, ADR-0086 addendum
2026-12-07, `docs/adr/0086-rule-of-two.md:720-722`), it pushes `HEAD:refs/for/<base>/<topic>` and Forgejo opens the
PR (AGit). ukubi-game is one of the 13, so today's `worker-ukubi-game` can only land work by AGit. ukubi-ui is on
neither ADR-0086 list: the bot became a write collaborator there on 2026-12-08 (`definitions/worker-ukubi-ui.yaml:10-11`),
after the addendum. So the lists in ADR-0086 are a snapshot; the forge's live collaborator rights are the truth, and
the role reads them, not a list.

Each role carries, in code: its bot, its git mode and identity (`fleet-dev@bnei.dev`), its sidecar tools, its deny
list, its registry passthroughs (§4), its default model, its trust rule, which roles it may start (`ops` → `ops` single-shot; `foreman` → `dev`, `reviewer`), a short role prompt
(for `dev`: the branch and PR rule now copied into two files) and its pod resources. A new role is a code change and
an ADR amendment, the same bar as today's ceiling.

`dev` refuses, in code, every repo whose branch push reaches deploy or CI infrastructure: infra-bootstrap and
ukubi-ci (both write for the bot, ADR-0086 addendum 2026-12-07, `docs/adr/0086-rule-of-two.md:722`).

### 3. What a session chooses (the runtime shape)

A session is **who × where × role**, chosen when it is created:

- **who:** prompt (appended after the role prompt), model within `definitions.ModelCeiling` (`load.go:38-39`) and
  within the client's `models` list; a client with no list gets the role's default model only, so a foreman cannot pick
  Opus on the owner's subscription with no cap. The console picks any ceiling model (ADR-0077 when empty), thinking, skills, lifecycle (`resident`, `single-shot`; `standing` only by an
  admin's Start, ADR-0084), an optional persona and output schema;
- **where:** one repo from the fleet's repo list, cloned on demand the way a console repo session is today
  (`provisioner/internal/k8s/session_storage.go:64-106`, one PVC per session);
- **role:** one of §2.

**The creator never sets power.** Power is the role, and the creator only names it. A client file lists the roles it
may start (`roles: [dev]`), the repos (`repos:`, required; an empty list grants nothing) and optionally the models.
Only the console, with the owner at it, may pick any repo, through the `owner` role (§2). Core checks all three at `Open`, `Invoke` and
`SpawnWorker`. The reason `repos` is required: `ukubi-fleet` is write on six repos (infra-bootstrap, ukubi-ci,
ukubi-go, ukubi-kit, vos-monolith, wedding-2026; `docs/adr/0086-rule-of-two.md:722`), and a bot branch push runs that
branch's workflows on `ukubi-build`, which holds the registry credential (`:708-710`). No
request field can add a tool, a host, a credential or a trust letter.

A **character** (ADR-0084) is a saved session shape: a named row holding who × where × role, a persona and a memory
repo, created and started by the owner in the console. `ops-lead` becomes the character `ops-lead` with role `ops`.

### 4. The vault is derived per role and repo

- Core builds the vault spec from (role, repo), not from a file. `dev` on `ukubi-game` gets a vault `dev-ukubi-game`
  whose forge services are exactly today's `worker-ukubi-game` services: `/MohammadBnei/ukubi-game/*`,
  `/MohammadBnei/ukubi-game.git/*`, `/repos/MohammadBnei/ukubi-game/*`
  (`definitions/worker-ukubi-game.yaml:31-33`).
- The provisioner reconciles a vault lazily at the first warm of a pair and prunes pairs unused for 7 days (its prune
  already keeps a `keep` set, `vault.go:675-695`).
- So a `dev` session can push to the repo it was started on and nowhere else, as today, without a file per repo.
- The registry passthroughs are a list per role in code (core `egressHosts` and provisioner `vault.EgressHosts` stay
  the ceiling). `dev` gets the Go proxy and sumdb, npm and the forge npm path, later crates.io and PyPI when a repo
  needs them. A role an untrusted party can wake (`reviewer`, `responder`) gets none unless it needs one:
  `proxy.golang.org` fetches any origin on request, so it can carry data out (ADR-0065 amendment 2026-12-08).

### 5. One workspace image: the ukubi-ci runner image, as a base

`ukubi-ci/runner-image/Dockerfile` (ukubi-ci `origin/main`) is `catthehacker/ubuntu:act-24.04` plus Go 1.27.4, Node
22, bun 1.4.4, Rust 1.99.1 and 1.98.0, buf, golangci-lint, helm, uv, yq, Playwright 1.62.1 Chromium and protoc, all
pinned and checksummed, built as `registry.bnei.lan:5000/ukubi-ci-runner:<sha12>`.

It fits a worker pod **as the base, not as is**:

- It lacks the worker itself: the Claude Code CLI, `worker/src`, the baked plugins, `tea`, `gh` and rtk
  (`worker/Dockerfile:14-45`, `:300-312`). `worker/Dockerfile` becomes `FROM ukubi-ci-runner@<digest>` and keeps its
  worker layers.
- Go sits in the tool cache (`/opt/hostedtoolcache/go/<v>/x64`), not on `PATH`: the worker image adds it.
- The CI image's tool trees belong to uid 1001; the worker runs as `bun`, uid 1000 (`worker/Dockerfile:200-202`). The
  worker moves to uid 1001.
- It is a few GB (Rust, Playwright): the first pull on a node is slow, later warms hit the node cache. The Talos
  runners already pull it from the same registry.
- `repos.image` (`provisioner/internal/k8s/pod.go:220-224`, `:478-484`) and the overrides file's `image` go: CI's
  image is the one source for tools.
- Existing session PVCs hold files owned by uid 1000. A new pod running as 1001 cannot write them: an init container
  chowns `/workspace` on the first warm after the switch (`fsGroup` does not change owners).

### 6. Where the gate checks stay

- Cluster-access repos: no role session runs on one, as no definition session does today
  (`core/internal/dashboard/server.go:240-241`, `:1644-1646`). Only the `owner` role, from the console, reaches them. infra-bootstrap is
  one (`clusterAccess: true` in infra-bootstrap's `gitops/bootstrap/fleet-repo-overrides.yaml:32-34`), so it is
  excluded for every role today. The `dev` constant in §2 keeps it excluded if that file changes.
- The pin: core synthesizes the effective spec from (role, repo, who) at create, stores it on the session row and
  hashes it, so `agentSpecOf` and the spec gate (`core/internal/coreserver/agent_spec.go:27-53`, `:110-125`) and
  `definitionWarmable`'s pod profile keep working. A role change in a release changes the hash, and a re-warm of an
  older session fails closed, as a changed definition does today (`server.go:1640-1643`). So a release that changes
  the role table ends the pin of every long-lived (resident-lifecycle or standing) session at its next warm: they must
  be started again.

## Field-by-field migration

Every field of `Spec` (`core/internal/definitions/spec.go:45-74`) and `ClientSpec` (`spec.go:299-320`).

| Field | Fate | Why |
|---|---|---|
| `extends`, `abstract` | dropped | No files to inherit from. Key replace was the source of silent drops (`workspace-base.yaml:1-3`). |
| `audience.group` | role | Who may start a role: `platform-admins` for every role. `shared-notes` served only `opus-workspace`, the one path open to non-admins; deleting it closes that path (decision 8). |
| `invokers` | dropped | Replaced by the client's `roles`. One side of the agreement is enough with a handful of roles. |
| `embed.origins` | client | Where an island may embed is a surface, not power: it moves to the island's client entry. |
| `credentials.vault` | derived | `<role>-<repo>` (§4). The name check (`load.go:507`) goes with it. |
| `credentials.services` | derived | From the role's bot and the session's repo. On Forgejo they were always the same token (Context). |
| `credentials.egress` | role | A passthrough list per role in code (§4). |
| `workspace.repo` | per session | Chosen at create, like `cd`. |
| `git.mode` | role | `owner` and `dev` push (`dev` by AGit on read repos), `reviewer` fetch only, `resident`, `ops` and `responder` none. |
| `git.branch` | dropped | Never enforced (`load.go:614-616` checks it non-empty). The branch name rule is in the `dev` role prompt; branch protection is the wall. |
| `git.identity` | role | One author per role (`ukubi` for `owner` as today, `fleet-dev`, `fleet-reviewer`, `fleet-resident`, `fleet-ops`, `fleet-responder`). |
| `model` | per session, bounded | Within `ModelCeiling` (`load.go:38-39`) and the client's `models`; the role sets the default an unlisted client gets. |
| `thinking` | per session | Effort is not power. |
| `mode` | fleet | `auto` by default; the ceiling `auto, default, plan` (`load.go:46-48`) stays fleet-wide. |
| `systemPrompt.append` | per session | Who the agent is, appended after the role prompt. |
| `skills` | per session | And the context packs (ADR-0063), unchanged. |
| `tools.allow` | dropped | Skipped in `auto` already (`session.ts:607-617`). |
| `tools.deny` | role | A fixed list per role in code. It binds in every mode (`session.ts:2010-2016`) but is defense in depth: Bash in `auto` gets around it. The bound is the credential: `resident`, `reviewer`, `ops` and `responder` hold no write credential. |
| `sidecarTools` | role | The tool list of §2. Core still checks each call against the trust set (ADR-0086 §2). |
| `lifecycle` | per session | `standing` stays admin-only through Start (ADR-0084). |
| `output.schema` | per session | An `Invoke` input; the responder's schema moves into core next to the catalogue it feeds. |
| `owns` | character / derived | A character's routing. `agent-reviewer` on a PR routes to `reviewer` × the PR's repo, so no file per repo. |
| `subscribes` | code | The responder's alert types, next to the dispatcher. |
| `resources` | role | Standing characters keep Guaranteed QoS (ADR-0084 §9). |
| `limits.maxTurns` | dropped | ADR-0008: no cap by default; agent-fleet #523. |
| `limits.timeout`, `startupBudget`, `maxParks`, `answerTimeout` | fleet defaults | One value per lifecycle in code; `DefaultMaxParks` exists (`spec.go:297`). |
| `limits.concurrency` | role | A slot count per role, read where `ReserveSlot` reads it today. |
| `limits.spawns` | role | Runaway guard for `ops` and `foreman`, in code. |
| `limits.turnsPerDay` | dropped (decision 5) | The gateway key's daily budget (ADR-0088) bounds cost. |
| `trust.untrusted` | role | `reviewer` may be woken untrusted and `responder` always is; `owner`, `dev`, `resident` and `ops` never. |
| `trust.scale` | code | Catalogue bounds, next to the catalogue (ADR-0086 §3). |
| `cluster.read`, `logNamespaces`, `logJobs` | role | `ops` and `responder` only. |
| `spawns.allow` | role | Which roles a role may start (§2). |
| `persona` | character | How the game draws it; not power. |
| client `tokenRef`, `actors`, `announceSessions`, `maxParked`, `answers` | kept | Unchanged. |
| client `definitions` | `roles`, `repos` (required), `models` (optional) | The creator names a role, never rights. |

## Security

**What each wall enforces today, in code:**

- Forge rights: `ukubi-fleet` is write on the repos without an unprotected `deploy` branch and read on the 13 with one
  (ADR-0086 addendum 2026-12-07). Default branches refuse its push and merge. `max_repo_creation` is 0.
- Fence: the CNP (`definition-egress.yaml`) and the vault's deny policy with passthrough registries, refused at warm if
  absent (`provisioner/internal/k8s/pod.go:1083-1093`).
- Policy: `fleetDecision`/`scriptDecision` in the worker, the rule of two per method in core.

**What is new:** the vault scope comes from the session's repo instead of a file; one fleet egress list; the role table
in code; clients name roles.

**Risks, stated plainly:**

- **A `dev` bot on every repo.** If `dev` held the write token on every owner repo (the owner vault shape repo pods
  have today, `vault.go:445-503`), one injected session could push branches and workflows to any write repo. A bot
  branch push runs that branch's workflows on any runner label, `ukubi-build` included (ADR-0086 amendment
  2026-12-07). That is far wider than one repo. Branch protection stops main, not the runner. This ADR keeps the
  per-repo scope (§4), so the blast radius stays one repo per session. What widens is who chooses the repo, so a
  client must list its repos (§3) and `dev` refuses infra-bootstrap and ukubi-ci in code.
- **infra-bootstrap.** A merge to its main changes the cluster, and `ukubi-fleet` holds write there today. Branch
  protection keeps merges the owner's, but a branch push still runs its workflows. It is excluded today through
  `clusterAccess` (§6), for every role. This ADR adds a code constant so an edit to the overrides file cannot reopen it
  to `dev`.
- **AGit on the 13 read repos.** Whether an AGit PR's workflows run with the repo's secrets is not verified. Check it
  before a client adds a new read repo (decision 12).
- **Secrets the per-repo vaults held.** On Forgejo, none that differ per repo (Context). The per-definition gateway
  keys (`LLM_GATEWAY_KEY_FLEET_<NAME>`, ADR-0088) become one key per role, each with a budget. The GitHub-era PATs
  (`GH_DEV_NOTES`, `definitions/README.md:82-95`) go with their files. A repo whose tests need a secret gets it the way
  its CI does, never through the vault.
- **Venice models reading untrusted text.** `dev` runs on gateway models (`deepseek-v4-1-flash` today) and reads issue
  and PR text. Their resistance to injection is unmeasured. No wall depends on the model: the forge rights, the fence,
  the rm/sudo ask and the one-repo vault hold for any model. Accepted, with ADR-0086 §1's revisit trigger.
- **The rule of two does not cover a session's own tools** (ADR-0086 §1 scope): a `dev` session's `git push` and `tea`
  are bounded by walls 1 and 2 only. That is unchanged.
- **WebFetch** is already closed to definition pods by the built-in ceiling (`session.ts:422-430`), so the fence costs
  nothing new there.

## Migration order

Small PRs, each revertable, each behind green CI and a fresh review:

1. This ADR.
2. **core: the role table and the synthesized spec.** `roles` builds the same effective `Spec` the loader builds today,
   so the pod profile, vault and worker paths do not change. Test: `dev` × `ukubi-game` equals today's
   `worker-ukubi-game` spec minus `limits.maxTurns`, `tools.allow` and `git.branch`, plus `set_session_meta` and
   `run_code` in `sidecarTools`, and nothing else.
3. **AgentService: `Open`/`Invoke`/`SpawnWorker` take (role, repo, who).** Clients gain `roles` and `repos`; a client
   that still lists `definitions` keeps working for one release.
4. **`worker-ukubi-game`, `worker-ukubi-ui` → `dev` × repo.** The `mac` and `foreman` clients switch to `roles: [dev]`;
   the foremen's MCP bridge sends the repo. Both clients list their repos (`ukubi-game`, `ukubi-ui`) and no models
   (role default, DeepSeek). Delete both files.
5. **`agent-reviewer-agent-fleet` → `reviewer`.** `@agent-reviewer` on any fleet repo's PR wakes `reviewer` × that
   repo. Delete the file.
6. **`ops-lead`, `ops-worker` → `ops`; `alert-responder` → `responder`.** `ops-lead` becomes a character row (prompt,
   persona, memory `agent-ops-lead-memory` kept by name). `alert-responder` stays off
   (`definitions/clients/bridge.yaml:15-18`).
7. **`game-*` residents:** retired village by village as each foreman goes live (ADR-0089 §4). Until then the
   `ukubi-game` client gets `roles: [resident]` and its repos, and opens `resident` × repo. The
   `local/kind/definitions/` mirror follows.
8. **Console repo sessions** become the `owner` role (§2) with no behaviour change: the owner vault shape and open
   egress, no `fleet.bnei.dev/definition` label, so the CNP does not select them. Only their vault narrows to the
   session's repo. They are fenced only when decision 3 lands.
9. **Worker image `FROM ukubi-ci-runner@<digest>`**, uid 1001 with the chown init (§5), Go on `PATH`; drop
   `repos.image`. Core drops the overrides `image` field first; an unknown field there is only a warning
   (`core/internal/repos/sync.go:71`), so infra-bootstrap can remove it afterwards in any order.
10. **Delete the definition loader parts** (`extends`, `tools`, `limits`, per-file vaults, `credentials`), the
   `agent_definitions` sync, `dev-dream-analyst`, `dev-notes`, `opus-workspace` and `workspace-base`.

## Alternatives considered

- **Keep ADR-0062.** Reviewed files, a strict ceiling, and it works. Rejected: it is a second source of truth beside
  the forge's rights, it grows one file per repo per job, and half its knobs no longer bind (Context).
- **Derive agents from infra-bootstrap's app registry** (infra-bootstrap ADR-0071). An app's entry would name its repo,
  and the agent would follow. Rejected: the registry lists deployed apps, not repos (ukubi-ci, ukubi-kit and ukubi-go
  have no app), and it moves agent power into the cluster repo, where every merge changes the cluster. The fleet's repo
  list already comes from the forge (`forgejo.go:105-141`).
- **Fully runtime agents created with any rights.** The creator names tools, hosts and credentials per request.
  Rejected: the creator sets the power. A foreman or the game, both reading untrusted text, could then raise their
  own workers' rights.

## Consequences

- One place answers "what can this agent do": its role, in code. One place answers "where": its repo.
- A new repo needs no change to roles; a client that should use it adds it to its `repos` list (a grant, not
  onboarding). The console reaches it as soon as the bot collaborates on it.
- `definitions/` shrinks to the client files, or to one file.
- Changing a role needs a release, as changing a definition does today (ADR-0062 §2).
- Pods get heavier with the CI image, and tools match CI.
- The console loses the per-definition view; it shows role × repo instead.

## Open decisions for the owner

1. **Vault scope for `dev`.** Per (role, repo) as in §4, or the owner-wide write token? *Recommended: per repo.* It
   keeps today's blast radius at no file cost.
2. **infra-bootstrap and ukubi-ci in `dev`.** infra-bootstrap is excluded today via `clusterAccess`. *Recommended:* a
   code constant excluding both, so an overrides edit cannot reopen them.
3. **The fence for the owner's console sessions.** Today they have open egress (ADR-0086 §7). *Recommended:* fence
   every unattended role now, and fence console sessions once the registry list has run a week without a blocked build.
4. **Roles in Go or in one small YAML file.** *Recommended: Go,* released and tested with the code that enforces them.
   A file would bring back a second source of truth.
5. **Budgets.** *Recommended:* drop `turnsPerDay`; keep spawn caps for `ops` and `foreman` as code constants; one
   budgeted gateway key per role bounds cost. Claude-model sessions then have no daily cap, as repo sessions today.
6. **`game-*` residents.** *Recommended:* retire with the foremen; `resident` × repo in the meantime.
7. **One bot per role.** *Recommended: no new bot now.* `dev` uses `ukubi-fleet` write, `reviewer` uses
   `ukubi-review`, `ops` uses typed tools. Add a bot only when two roles need different forge rights on the same repo.
8. **Islands** (`dev-notes`, `opus-workspace`) target GitHub repos the Forgejo fleet no longer serves.
   *Recommended: delete;* an island that returns is a `dev` session behind an island client. This drops
   `shared-notes`, the only audience open to non-admins.
9. **The `resident` role.** A role with the model key only and a read-only deny list (defense in depth; the bound is
   that it holds no forge credential). *Recommended: yes,*
   rather than giving the game `reviewer` and its `submit_review`.
10. **`repos` required on every client.** *Recommended: yes;* an empty list grants nothing, only the console picks
    any repo.
11. **Model allow-lists per client.** *Recommended: yes;* unlisted clients get the role's default model.
12. **`dev` on the 13 read repos.** It lands work through AGit, not a branch push. Whether an AGit PR runs workflows
    with the repo's secrets is unchecked. *Recommended:* until checked, `dev` on a read repo keeps today's exposure
    (AGit, as `worker-ukubi-game` does now); the check gates adding new read repos to a client's `repos`.
