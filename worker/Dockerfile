# Build context must be the agent-fleet/ repo root (not worker/):
#   docker build -f worker/Dockerfile -t <tag> .
#
# Bun runs the TypeScript sources directly (no separate tsc build stage/dist
# output needed) — smaller image, faster startup, per Mohammad's call to
# standardize this repo's JS runtime on Bun.
# The Go toolchain, from the official image rather than a go.dev download: a
# lossy route from home to Google reset the 70 MB go.dev fetch mid-stream and
# failed the v6.0.1 image build (2026-10-20). Same tag as core,
# provisioner and sidecar use, so the runner already has it cached and the
# worker's Go matches the Go the components are built with.
FROM golang:1.27 AS gotoolchain

FROM oven/bun:1-slim
# procps is not optional: the bundled Claude Code CLI kills subprocess trees
# via tree-kill, which on Linux shells out to `ps -o pid --no-headers --ppid
# <pid>`. oven/bun:1-slim ships no `ps`, and Bun's child_process.spawn throws
# ENOENT *synchronously* (Node emits an async 'error' event tree-kill handles),
# so the CLI died mid-session with "Claude Code process exited with code 1" —
# task 41b11fd4, 2026-08-11, hit while requesting an e2e env.
#
# This is the BASE apt step: only what the heavy layers below need (git for the
# plugin clones, curl + ca-certificates for gh/rtk/uv) plus procps. Every layer
# after it is rebuilt and re-pushed when it changes, about 850 MB (#307 added
# one package here and release 6.16.0's build-push took 630s). New system
# packages go in the extras step further down, not here.
# Unpinned installs below: docker.yml passes the ISO week, so a cached layer
# is refreshed at least weekly instead of living forever.
ARG CACHE_WEEK=none
RUN apt-get update && apt-get install -y --no-install-recommends git curl ca-certificates procps \
    && curl -fsSL https://cli.github.com/packages/githubcli-archive-keyring.gpg -o /usr/share/keyrings/githubcli-archive-keyring.gpg \
    && echo "deb [arch=$(dpkg --print-architecture) signed-by=/usr/share/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" > /etc/apt/sources.list.d/github-cli.list \
    && apt-get update && apt-get install -y --no-install-recommends gh \
    && rm -rf /var/lib/apt/lists/*
# Pinned, like the SDK in worker/package.json — and for the same reason that
# comment gives. This install was unpinned, so it re-resolved on every rebuild
# while the SDK beside it was held exact, which defeated the pin: the image
# carries TWO Claude Code versions (this global CLI, and the one bundled inside
# @anthropic-ai/claude-agent-sdk), and only one of them was controlled.
#
# The global CLI is what the `claude plugin install` steps below run at BUILD
# time. The SDK's bundled copy is what actually runs a session. They are
# allowed to differ; they are not allowed to drift silently.
ARG CLAUDE_CODE_VERSION=2.1.336
RUN bun install -g @anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}

# The toolchain the session's builds and tests actually run on. This used to
# live in a second pod that the fleet staged from a per-repo "recipe"; after
# docs/adr/0048 §6 the agent builds and tests in its own pod with plain Bash,
# so the toolchain has to be here.
#
# Go is the upstream build rather than apt: Debian slim's golang lags far
# enough behind to fail on a modern go.mod's toolchain directive. Copied from
# the gotoolchain stage above.
COPY --from=gotoolchain /usr/local/go /usr/local/go
ENV PATH="/usr/local/go/bin:${PATH}"

# Playwright's MCP server and system libraries — but NOT the browser binaries.
#
# `playwright install --with-deps chromium` used to run here and cost 2.45 GB
# of the image: 2.0 GB of browser builds, ~400 MB of X/graphics system libs,
# ~40 MB of npm packages. Only the last two actually need to be baked. The
# browsers are large, version-pinned, and never written at runtime, so they
# live once on the shared PVC and are mounted read-only at
# PLAYWRIGHT_BROWSERS_PATH (provisioner/internal/k8s/pod.go) instead of being
# copied into a layer on every node for every image version.
#
# `install-deps` rather than `install --with-deps`: same apt packages, no
# browser download. The deps must stay in the image regardless — they are apt
# packages installed as root at build time, which a mounted directory cannot
# provide.
#
# Verified by driving a real browser_navigate against a read-only mount, not
# by checking that a file exists — docs/adr/0044's whole lesson.
#
# Both packages are PINNED, and that matters more now than it used to. The
# browser builds live on the shared PVC (docs/adr/0051) and are installed by a
# Job running this image, so the build numbers these two versions resolve are
# what the cache holds. Unpinned, any rebuild could shift them and leave every
# session pointed at a browser build that is no longer there. EnsureBrowserCache
# recreates its Job when the image changes, so a deliberate bump repairs the
# cache on the next provisioner start — but only because the bump is deliberate.
#
# docs/adr/0044's finding is intact and still load-bearing:
# @playwright/mcp bundles a DIFFERENT playwright-core than `playwright` does,
# so it resolves a different browser build number and refuses to start on the
# one the first install put down. BOTH browser builds are required, and the
# server must be launched with `--browser chromium` (see session.ts). That is
# now the browser-cache Job's job (provisioner/internal/k8s/browsercache.go),
# which runs both install commands against the shared PVC — the two halves
# still have to stay together, they just live somewhere else.
ARG PLAYWRIGHT_VERSION=1.65.1
ARG PLAYWRIGHT_MCP_VERSION=0.0.85
RUN bun install -g playwright@${PLAYWRIGHT_VERSION} @playwright/mcp@${PLAYWRIGHT_MCP_VERSION} \
    && bunx playwright install-deps chromium \
    # bun's global install does NOT put @playwright/mcp's own bin on PATH —
    # only `claude` and `playwright-core` end up in the global .bin, so the
    # server was unreachable by name. Caught by running the binary in the built
    # image rather than by trusting the install to have worked, which is the
    # whole lesson of docs/adr/0044. Symlinked explicitly so session.ts can
    # name a command instead of hardcoding a node_modules path.
    #
    # -f, because whether bun links this bin itself depends on the
    # @playwright/mcp release: a version that does link it makes a bare `ln -s`
    # fail the build on "File exists". Overwriting is safe — same target.
    && ln -sf /root/.bun/install/global/node_modules/@playwright/mcp/cli.js /usr/local/bin/playwright-mcp \
    && chmod +x /usr/local/bin/playwright-mcp \
    # Same treatment for `playwright` itself, and for a second consumer: the
    # browser-cache Job (provisioner/internal/k8s/browsercache.go) runs BOTH
    # installers, and it used to reach them via `bunx`. `bunx @playwright/mcp`
    # re-resolved the package from npm at Job runtime, which pinning here cannot
    # reach — so the cache held whatever build *latest* wanted while every
    # session ran the version pinned above. Naming a binary on PATH is what
    # makes these ARGs the single source of the build numbers.
    && ln -sf /root/.bun/install/global/node_modules/playwright/cli.js /usr/local/bin/playwright \
    && chmod +x /usr/local/bin/playwright \
    # RUN, not `test -x` — a symlink to a file that cannot execute is still a
    # symlink, and it fails in the Job rather than here. docs/adr/0044.
    && playwright --version \
    && playwright-mcp --version

# rtk (Rust Token Killer) — same tool-output compression proxy Mohammad runs
# locally (github.com/rtk-ai/rtk, Homebrew formula "rtk"). Static musl
# binary from GitHub releases, no Rust toolchain needed in this image.
#
# Pinned, not `releases/latest`: the tarball is the whole tool, and an
# unpinned URL re-rolls it on every rebuild. (This used to say "keep in step
# with e2e-runner/Dockerfile"; that directory went with the sandbox in
# docs/adr/0048 §6 and this is now the only place rtk is installed.)
#
# Nothing in worker/src calls it. The binary exists so that the AGENT can type
# `rtk go test ./...`, which fleet-shared/CLAUDE.md asks it to do by default
# (issue #229). It used to be invoked from canUseTool, which meant the command
# a human approved was not the command that ran; that is deleted. A hook entry
# in a settings.json would not work either — the Agent SDK does not run hooks
# declared in settings files.
ARG RTK_VERSION=v1.2.0
RUN curl -fsSL https://github.com/rtk-ai/rtk/releases/download/${RTK_VERSION}/rtk-x86_64-unknown-linux-musl.tar.gz \
    | tar -xz -C /usr/local/bin rtk

# uv — Python package/venv manager, installed for the same reason python3 is:
# a target repo that needs it should not have to bake its own image, and
# provisioner/internal/k8s/pod.go already exports UV_CACHE_DIR for it. Single
# static binary, pinned and fetched exactly like rtk above; `uvx` ships in the
# same tarball and is worth having for the same one-off-tool reason.
#
# Extracted into /usr/local/bin, which is ALREADY on the base PATH — nothing
# here prepends to PATH. That is deliberate: the one PATH mutation in this
# file is `/usr/local/go/bin` for Go, and putting a tools directory ahead of
# the image's own toolchain is the bug that killed the go-toolchain ingredient
# (docs/adr/0054).
ARG UV_VERSION=0.13.8
RUN curl -fsSL https://github.com/astral-sh/uv/releases/download/${UV_VERSION}/uv-x86_64-unknown-linux-musl.tar.gz \
    | tar -xz -C /usr/local/bin --strip-components=1 \
        uv-x86_64-unknown-linux-musl/uv uv-x86_64-unknown-linux-musl/uvx \
    && uv --version && uvx --version

# ponytail + caveman plugins (lean-code / terse-output personas, match
# Mohammad's own local Claude Code setup — github.com/DietrichGebert/ponytail,
# github.com/JuliusBrussee/caveman). Marketplace add/install are git-clone +
# file-copy operations, no Anthropic auth needed at build time. Installed
# here into the image's default $HOME (/root/.claude); worker/entrypoint.sh
# copies that once into $CLAUDE_CONFIG_DIR at pod startup, since that's the
# PVC path Claude Code actually reads at runtime (docs/adr/0033). Perms
# opened up (not just this dir — see the `worker` user creation below) so
# the non-root `worker` user can still read it to do that copy.
#
# PINNED to a tag, like RTK_VERSION above and for a sharper version of the same
# reason: `marketplace add <owner>/<repo>` floats on upstream's default branch,
# so an upstream commit breaks every build on every branch at once. That is not
# hypothetical — issue #211, 2026-08-19: caveman's manifest gained
# an `agents:` array of paths, and the CLI's plugin schema requires every
# component path to start with "./", so `install` died on `agents: Invalid
# input` and no image built until this pin landed. A CLAUDE_CODE_VERSION bump
# would not have helped; the manifest is simply invalid.
#
# `marketplace add` takes no --ref, so the pin is a tag clone added as a
# *directory* marketplace. The clones stay in the image on purpose: for a
# directory source the CLI records installLocation as the path you handed it
# rather than copying the repo into plugins/marketplaces/, so deleting them
# would leave a dangling path in the known_marketplaces.json that
# entrypoint.sh copies onto every session PVC. The marketplace name comes
# from each repo's marketplace.json (not the directory), so the
# `<plugin>@<marketplace>` ids below are unchanged — and they must keep
# matching fleet-shared/settings.json's enabledPlugins.
ARG PONYTAIL_VERSION=v5.3.3
ARG CAVEMAN_VERSION=v4.1.0
RUN git clone --depth 1 --branch ${PONYTAIL_VERSION} https://github.com/DietrichGebert/ponytail /opt/plugin-src/ponytail \
    && git clone --depth 1 --branch ${CAVEMAN_VERSION} https://github.com/JuliusBrussee/caveman /opt/plugin-src/caveman \
    && claude plugin marketplace add /opt/plugin-src/ponytail \
    && claude plugin install ponytail@ponytail \
    && claude plugin marketplace add /opt/plugin-src/caveman \
    && claude plugin install caveman@caveman

# Claude Code refuses to run with permissionMode "bypassPermissions"
# (`--dangerously-skip-permissions`) as root/sudo — a real crash hit live
# (task 405e2cd0, 2026-08-10) once a task's mode got set to
# bypassPermissions via the dashboard and every resume inherited it. `git`/
# `gh` push still work non-root; auth is the vault's, on the wire
# (docs/adr/0075), not an OS-level credential. Reuses the base image's own `bun` user (uid 1000)
# rather than creating a new one. chmod opens /root so entrypoint.sh's
# plugin copy (above) still works post-USER-switch.
RUN chmod -R o+rX /root

WORKDIR /app/worker
# Dependencies before source: the install below is a ~300 MB layer (the SDK's
# native CLI), and with docker.yml's --layers it is reused, built and pushed
# again only when package.json or bun.lock change. COPYing the whole of
# worker/ first made every source edit re-push it.
COPY worker/package.json worker/bun.lock ./
# --frozen-lockfile: the SDK bundles the whole Claude Code CLI, so a version
# drift here swaps the agent's entire runtime — including which binaries it
# shells out to. `^0.1.0` let that happen silently on any rebuild; the version
# is now exact in package.json and the build fails loudly if the lockfile
# disagrees rather than resolving something new.
#
# Since SDK 0.3.x the CLI is no longer a `cli.js` inside the SDK package: it is
# a NATIVE binary shipped as a per-platform optional dependency. Two resolve on
# linux-x64 (glibc + musl, ~300 MB each) and only the glibc one can run on this
# Debian base, so the musl copy is 300 MB of layer that can never execute.
#
# The binary is RUN, not `test -x`'d: running it is what proves it can run —
# the musl build is executable too, and fails only when something exec's it,
# i.e. in every session rather than once here. Its `--version` also gives the
# only cheap read of the SDK's bundled Claude Code, which is the version that
# actually serves a session (the global CLI above is build-time only). Asserting
# the two match is what makes the comment on CLAUDE_CODE_VERSION structural:
# they are allowed to differ, they are not allowed to drift silently. A bump to
# either one that leaves the other behind now fails the build with both numbers
# in the message.
#
# linux-x64 is hardcoded because PLATFORMS in .github/workflows/docker.yml is
# linux/amd64. Adding an arch there breaks this line — deliberately: the
# alternative is an image whose agent binary is for the wrong architecture.
#
# The cache mount keeps bun's download cache on the build box between builds;
# it is never part of the image. See docker.yml for what that costs.
#
# chown here, in the same layer, not after the source COPY: a chown -R in a
# later RUN rewrites every file under node_modules into a new layer, which is
# the 300 MB this ordering exists to stop pushing.
RUN --mount=type=cache,id=agent-fleet-bun,target=/root/.bun/install/cache set -eu; \
    bun install --production --frozen-lockfile; \
    sdk_cli="$(node_modules/@anthropic-ai/claude-agent-sdk-linux-x64/claude --version | cut -d' ' -f1)"; \
    if [ "$sdk_cli" != "${CLAUDE_CODE_VERSION}" ]; then \
        echo "SDK-bundled Claude Code is $sdk_cli but the global CLI is pinned to ${CLAUDE_CODE_VERSION}; bump one to match the other"; \
        exit 1; \
    fi; \
    rm -rf node_modules/@anthropic-ai/claude-agent-sdk-linux-x64-musl; \
    chown -R bun:bun /app

# Add new system packages HERE, not in the base apt step: anything above this
# line re-pushes ~850MB (and the ~300MB bun install) when it changes; an edit
# to this line rebuilds only this step and the source COPY below. CACHE_WEEK
# still busts the base apt step, so once a week is a full rebuild regardless.
# Runs as root: USER bun is last.
#
# python3 is an agent utility here, not a target-repo toolchain: the agent
# reaches for `python3 -c` constantly for JSON munging, arithmetic and one-off
# scripts, the same way it reaches for git/curl/gh, and independently of what
# the target repo is written in. That is why it belongs in the image rather
# than in docs/adr/0054's per-repo tools directory, which is for the languages
# a specific repo needs. fleet-shared/settings.json has meanwhile been
# allow-listing `Bash(pytest:*)`, `Bash(python -m pytest:*)` and `Bash(uv run:*)`
# against binaries that did not exist. uv (above) uses it at run time only.
RUN apt-get update && apt-get install -y --no-install-recommends python3 \
    && rm -rf /var/lib/apt/lists/* \
    && python3 -VV

# npx, for repos whose .mcp.json starts an MCP server with `npx -y <pkg>`
# (editable-blog's `svelte`, @sveltejs/mcp). The image has Bun's node shim but
# no npm, so Claude Code reported "mcp server svelte failed" and the session
# ran without its tools. `bunx -y` does the same fetch-and-run, verified with
# an MCP initialize handshake in a live worker pod (2026-11-15).
# ponytail: a shim, not npm. npx-only flags bunx lacks will fail; install npm
# when a repo needs one.
RUN printf '#!/bin/sh\nexec bunx "$@"\n' > /usr/local/bin/npx \
    && chmod 755 /usr/local/bin/npx

# tea, the Gitea/Forgejo CLI, beside gh while the fleet moves to Forgejo
# (git.bnei.dev; gh goes after the build plan's P5). Static Go binary, pinned
# like rtk and uv above and also by sha256, since gitea.com publishes a digest
# only for the .xz (the raw binary below hashes the same as that .xz unpacked).
# Down here, not beside gh, so a bump rebuilds one small layer.
#
# No `tea login add` and no config file: with GITEA_INSTANCE_URL set, tea builds
# its login from env, and with GITEA_TOKEN unset it takes GH_TOKEN, which is the
# vault placeholder the provisioner already sets (provisioner/internal/k8s/pod.go
# VaultPlaceholder). The pod never holds a Forgejo token: the vault overwrites the
# Authorization header on the wire (Basic x-access-token:<token> on Forgejo). A
# repo pod's owner vault carries ukubi-fleet's write token on its owner's paths;
# a definition pod's vault does on its one repo only, plus the read-only
# /api/v1/version, /user and /settings/api tea probes (ADR-0086 amendment
# 2026-12-07). The bot is a write collaborator and every default branch is
# protected, so a pod pushes feature branches and opens PRs with tea.
# ponytail: GH_TOKEN doubles as tea's placeholder; set GITEA_TOKEN in the pod
# env when gh and GH_TOKEN go.
ARG TEA_VERSION=0.16.0
ARG TEA_SHA256=9c142c8a0b31485eea2387031c1c404f12b7141075eb4ffbd7ced49441590636
RUN curl -fsSL -o /usr/local/bin/tea https://gitea.com/gitea/tea/releases/download/v${TEA_VERSION}/tea-${TEA_VERSION}-linux-amd64 \
    && echo "${TEA_SHA256}  /usr/local/bin/tea" | sha256sum -c - \
    && chmod 755 /usr/local/bin/tea \
    && tea --version

# kubectl, read-only cluster access for repo, role and role-character pods
# (ADR-0091 step 11a). Pinned to the cluster's server minor and sha256-checked.
# No kubeconfig: kubectl's in-cluster config reads the fleet-read token the
# provisioner projects at /var/run/secrets/kubernetes.io/serviceaccount.
ARG KUBECTL_VERSION=1.35.4
ARG KUBECTL_SHA256=b529430df69a688fd61b64ad2299edb5fd71cb58be2a4779dba624c7d3510efd
RUN curl -fsSL -o /usr/local/bin/kubectl https://dl.k8s.io/release/v${KUBECTL_VERSION}/bin/linux/amd64/kubectl \
    && echo "${KUBECTL_SHA256}  /usr/local/bin/kubectl" | sha256sum -c - \
    && chmod 755 /usr/local/bin/kubectl \
    && kubectl version --client
ENV GITEA_INSTANCE_URL=https://git.bnei.dev

# `bun` runs the version the repository names (package.json packageManager,
# .tool-versions, .bun-version), not the one `oven/bun:1` had on build day: a
# newer minor failed two tests that pass on a repository's pin. The image's own
# Bun moves aside and stays the fallback; bunx becomes `bun x` in the shim.
# `node` in the base image is a link to bun (Bun acts as Node by the name it is
# called by), so it is pointed at the image's Bun, not the shim: the shim would
# lose the name, and the fleet's own node-shebang tools (playwright-mcp) must not
# wait for a fetch or run on a repository's Bun. The cost: a repository's own
# node-shebang tools (vite, tsc) stay on the image's Bun unless run with bun --bun.
# Last of the root steps, so the installs above ran on the image's Bun.
# Not a PATH prepend (the bug adr/0054 names): the same name, same place.
COPY worker/bun-shim.sh /tmp/bun-shim.sh
RUN mkdir -p /usr/local/lib/fleet \
    && mv "$(command -v bun)" /usr/local/lib/fleet/bun-real \
    && install -m 755 /tmp/bun-shim.sh /usr/local/bin/bun \
    && ln -sf bun /usr/local/bin/bunx \
    && ln -sf /usr/local/lib/fleet/bun-real /usr/local/bun-node-fallback-bin/node \
    && rm /tmp/bun-shim.sh \
    && bun --version && bunx --version && node -p 1

# entrypoint.sh is 100755 in git, and COPY keeps the mode.
COPY --chown=bun:bun worker ./

USER bun
CMD ["./entrypoint.sh"]
