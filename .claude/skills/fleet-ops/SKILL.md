---
name: fleet-ops
description: Onboard a new target repo (give the ukubi-fleet bot user read access on Forgejo), walk the release/deploy pipeline, or inspect the live sessions for agent-fleet. Use when the user wants to add a new repo to the fleet, deploy a release, or check which sessions are running/stuck.
user-invocable: true
allowed-tools:
  - Read
  - Edit
  - Bash(git diff *)
  - Bash(git status *)
  - Bash(git log *)
  - Bash(psql *)
---

# /fleet-ops — operate the agent-fleet deployment

Three recurring ops jobs. See `docs/ARCHITECTURE.md` for the full topology
this assumes — there's no per-repo Deployment or PVC; the provisioner spawns
a single-shot, two-container worker pod per *warm* on demand, and a session
with no message has no pod at all (`docs/adr/0048` §1).

## 1. Onboard a new target repo

With `FORGE=forgejo` (the deployed setting in `k8s/provisioner/deployment.yaml`) a repo is in the
fleet while the bot user `ukubi-fleet` is a **read** collaborator on it and its owner is in
`FORGEJO_OWNERS` (provisioner default `MohammadBnei`). An admin bot is listed in an
ERROR log line, not in the fleet (`provisioner/internal/forgejo/forgejo.go`). No manifest, no
redeploy, no console form:

1. **Forgejo**: add `ukubi-fleet` as a write collaborator on the repo (ADR-0086, 2026-12-07) and keep the default branch's push and merge whitelists on the owner, no force push. Core's 60s tick inserts the
   row; the base branch is the repo's default branch. The repo arrives **active**; to keep the
   fleet off it, switch it off in the console's Settings → Repos (an inactive repo starts no
   new session; open ones keep working). OPEN: whether the reviewer bot `ukubi-review` needs a
   grant per repo, and where trusted logins are managed beyond `FORGEJO_TRUSTED_LOGINS`.
2. **Only if the defaults are wrong**: add an entry to infra-bootstrap's
   `gitops/bootstrap/fleet-repo-overrides.yaml`, keyed by `owner/repo` with
   the repo's forge `id` (Forgejo's repo id, from its API: `GET /api/v1/repos/<owner>/<repo>`):

   - `name`: the fleet name, when the forge name collides with another
     repo's or definitions already use a different one.
   - `baseBranch`: when the fleet should not work off the default branch.
   - `image`: the container image this repo's sessions run. Blank means the
     fleet's default worker image, which carries bun, Go, git, gh, tea and the
     Claude Code CLI (see `worker/Dockerfile` for the real list — it does
     *not* include `golangci-lint` or `buf`). Set it only when the repo needs
     a toolchain the default lacks (`docs/adr/0048` §6).
   - `clusterAccess`: whether this repo's sessions get the `kubectl` shim
     that RPCs to thot-executor (`docs/adr/0037`). A privilege grant, so it
     exists only here, behind a reviewed infra-bootstrap PR. Currently true
     for `infra-bootstrap` alone.

   An entry whose `id` does not match is ignored with an ERROR. An empty file
   revokes every override; a missing one changes nothing.
3. **Removal**: remove the bot's access (or delete the repo). The repo is hidden on the next tick
   and its row is deleted 7 days later, once no open session references it. More than 2 repos
   vanishing in one tick changes nothing and logs an ERROR (shrink guard): check the
   provisioner's `forgejo:` log lines first. To keep the fleet off a repo without removing it,
   switch it off in Settings → Repos instead.

There is nothing else to configure. No profile, no start command, no e2e
preview, no `run_command` — `docs/adr/0048` §6 deleted all of it along with
the sandbox pod.

### Bumping the browser toolchain

The agent's browser tools come from `@playwright/mcp` running as a **stdio
MCP server inside the worker container itself** (`worker/src/session.ts`'s
`playwrightMcpServer()`), so there is no snapshot to refresh and no tool list
to fetch — the SDK discovers them over the pipe it owns. The committed
playwright tool snapshot the sidecar used to serve, and the `e2e-runner`
image behind it, both died with `docs/adr/0048` §6.

What does need care is the pair of pinned versions in `worker/Dockerfile`:

```dockerfile
ARG PLAYWRIGHT_VERSION=1.65.1
ARG PLAYWRIGHT_MCP_VERSION=0.0.85
```

The browser **builds** live on the shared PVC, not in the image
(`docs/adr/0051`), installed by the `agent-fleet-browser-cache` Job that
`EnsureBrowserCache` fires on every provisioner start
(`provisioner/internal/k8s/browsercache.go`). Bumping either ARG changes
which build number the installers resolve; the Job is recreated whenever it
references a different image, so a deliberate bump repairs the cache on the
next provisioner start. It also recreates a Failed one, so a broken cache
retries instead of sitting dead.

Both versions must move together with care: `@playwright/mcp` bundles a
*different* `playwright-core` than `playwright` does and resolves a different
build number, which is why the Job runs both installers and why the server is
launched with `--browser chromium` (`docs/adr/0044`). Browser automation was
dead for the fleet's entire history behind that.

**Verify a bump by driving a real `browser_navigate` from a session.** A
populated `/browsers` and a launching MCP server are different claims — the
mismatch fails at launch, never at `ls`.

A newly installed repo is live on the next tick, selectable in the
new-session dialog fleet-wide. The only infra-bootstrap edit is an override
(step 2), never a per-repo Application.

## 2. Release / deploy walkthrough

`.github/workflows/docker.yml` is the pipeline; read it for the detail.
On a push to `main` (Forgejo Actions, shared ukubi-ci workflows (release.yml v0.11.1, images.yml v0.18.0)):

1. `release` (ukubi-ci `release.yml`, gated on the `ci` job (ci.yml, the
   lanes changed since the last tag) and `provisioner-mint`) pushes an annotated `X.Y.Z` tag on the tested commit.
   Nothing is committed to `main`; `CHANGELOG.md` is history only.
2. `images` (ukubi-ci `images.yml` v0.18.0, `ukubi-build` runner) builds the
   tag's seven images (core, migration, executor, foreman, provisioner, worker,
   sidecar) one after another with `buildah` and pushes `<sha12>` tags to Zot at
   `registry.bnei.lan:5000`; `executor` also pushes `latest`. One pin commit on
   the `deploy` branch holds every pin, one file each (`image-core.yaml`,
   `image-migration.yaml` for `.hooks.migrate.image.tag`, and `image-<name>.yaml`
   for `.images.<name>` of foreman, provisioner, worker and sidecar, under
   k8s/). ArgoCD layers them over `k8s/core.yaml` and the provisioner wrapper; one commit means one sync with core and migration
   pinned together. `executor` has no pin (it floats on `latest`). The
   provisioner's and core's `FLEET_VERSION` is baked into each image by `version-arg` (the
   release being built), so the provisioner's definitions ref follows each release with no
   hand bump; core's stays hand-set (display only). A PR builds no image.
3. ArgoCD syncs `core` (two-source chart Application) and `provisioner`
   (standalone plain-manifest Application). `db/migrations/` is applied by
   the `migration` image as a `PreSync` hook on `core`'s Application
   (`docs/adr/0030`); `core` embeds no schema.

Check current live tags: the pin files on the `deploy` branch
(`git fetch origin deploy && git grep tag: origin/deploy`), and
`grep 'image:' k8s/provisioner/deployment.yaml`. Check what actually reached the registry —
a green build is not the same claim, and anonymous read means no auth:

```bash
curl -s http://registry.bnei.lan:5000/v2/_catalog
curl -s http://registry.bnei.lan:5000/v2/agent-fleet-worker/tags/list
```

Retention keeps only the **last 3 tags per image** plus `latest`
(infra-bootstrap `gitops/platform/values/zot/values.yaml`), so a rollback
deeper than 3 releases needs the images rebuilt and pushed, which no
workflow path does today. Runner/build/disk problems on the box itself go
through infra-bootstrap's `/build-runner-ops`.

Check what's actually running:
`kubectl get pods -n agent-fleet -o wide` — expect `core` and
`provisioner` Deployments, zero-or-more two-container
`worker-<shortSessionId>` Pods (one per warm session — see
`WorkerResourceName`/`shortID` in `provisioner/internal/k8s/names.go`), and
a completed `agent-fleet-browser-cache` Job (via `/k8s-ops` in
`infra-bootstrap` if you need cluster access set up).

Never merge to `main` or edit `k8s/core.yaml`/`k8s/provisioner/*.yaml`'s
pinned versions without confirming — every push to `main` cuts a release, and
a release redeploys the two persistent
services and changes what image every *future* worker/sidecar pod spawns
with (in-flight pods keep running their already-pinned image).

## 3. Inspect the live sessions

There is **no queue** — no `tasks` table, no status enum, no lease renewal,
no retry counter (`docs/adr/0048` §2). A session is the durable unit and a
pod is ephemeral compute attached to it; what a session "is doing" is
`pod_phase`, which core's 60s reconcile loop writes from what Kubernetes
actually reports (`core/internal/sessions/reconcile.go`).

```sql
-- what has a pod right now
SELECT id, repo, pod_phase, permission_mode, last_entry_type, last_active_at
FROM sessions
WHERE archived_at IS NULL AND pod_phase IS NOT NULL
ORDER BY last_active_at DESC NULLS LAST;

-- the live count MAX_IN_FLIGHT_TASKS (default 5) is checked against. Keep this list in
-- step with `livePhases` in core/internal/sessions/store.go, which is the
-- real one. A session stuck non-terminal costs one permanent slot and
-- nothing errors until the cap is hit — which is why the check for that
-- class of bug is "run six sessions and open a seventh".
SELECT count(*) FROM sessions
WHERE archived_at IS NULL AND pod_phase IN (
  'POD_PHASE_PROVISIONING', 'POD_PHASE_CREATED',
  'POD_PHASE_SCHEDULED',    'POD_PHASE_RUNNING'
);

-- recent history for one repo
SELECT id, title, pod_phase, last_error, created_at, updated_at
FROM sessions WHERE repo = '<repo>' ORDER BY created_at DESC LIMIT 20;

-- what a session actually did: its transcript
SELECT seq, "from", type, left(text, 200), created_at
FROM transcript WHERE session_id = '<sessionId>' ORDER BY seq;

-- the repos the fleet can reach, and which it uses (docs/adr/0074)
SELECT name, url, base_branch, image, cluster_access, active FROM repos ORDER BY name;
```

Connect via the `AGENTFLEET_DB_*` credentials (Infisical, `agent-fleet-nygh` folder `/core`
project) — `core` is the **only** component with these
(`docs/adr/0020` point 1); `provisioner`/`sidecar`/`worker` hold none.
Pod lifecycle events update `pod_phase` but are not journaled
(`docs/adr/0055`); their history is in Loki. For diagnosing *why* a specific
session is stuck rather than just listing state, use `/fleet-debug` instead.
