# Build context must be the agent-fleet/ repo root (not provisioner/),
# since this needs go.work + proto/gen/go as siblings:
#   docker build -f provisioner/Dockerfile -t <tag> .
#
# No schema embed needed here (unlike core) — the provisioner holds no
# Postgres credentials at all (docs/adr/0020 point 1); Kubernetes itself is
# the source of truth for pod/session state.
FROM golang:1.27 AS build
WORKDIR /app
COPY proto/gen/go ./proto/gen/go
COPY provisioner ./provisioner
# go.work.sum: checksums only the workspace needs. Today that is core's
# google.golang.org/genproto (via golang-migrate); without the file every
# build asked sum.golang.org, and a lossy route to Google failed the image
# builds on 2026-10-20. The other images copy it for the same guarantee.
# Nothing checks it is current: a stale file only falls back to sumdb.
COPY go.work.sum ./
# A fresh, minimal go.work scoped to only what's copied into this image —
# the repo-root go.work (dev convenience, also lists core/sidecar) isn't
# portable across a partial build context.
RUN go work init ./proto/gen/go ./provisioner
WORKDIR /app/provisioner
# The release is baked into the final image as FLEET_VERSION (below), from docker.yml's version-arg.
# Cache mounts: the Go build and module caches stay on the build box between
# builds, outside the image. See docker.yml for what that costs.
RUN --mount=type=cache,id=agent-fleet-gobuild,target=/root/.cache/go-build --mount=type=cache,id=agent-fleet-gomod,target=/go/pkg/mod \
    CGO_ENABLED=0 go build -o /out/provisioner ./cmd/provisioner

# Not distroless: as of docs/adr/0019, the provisioner owns the shared
# PVC's entire git lifecycle itself (clone/fetch, internal/git) and shells out
# to `git`. No `gh` since docs/adr/0075: its git auth is App tokens in env.
# ca-certificates is also the base of the repo pods' CA bundle (EnsureVaultCA).
FROM debian:12-slim
# Unpinned installs below: docker.yml passes the ISO week, so a cached layer
# is refreshed at least weekly instead of living forever.
ARG CACHE_WEEK=none
RUN apt-get update && apt-get install -y --no-install-recommends git curl ca-certificates rsync \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/provisioner /provisioner
# The release this image is (ukubi-ci images.yml version-arg: X.Y.Z on a release tag). It is also the ref the
# provisioner reads definitions/ and packs/ at (docs/adr/0062), so a new release reads its own definitions with no
# hand bump. A build outside a release gets X.Y.Z+sha12 or a -dev version, which is no tag: such a build needs
# FLEET_DEFINITIONS_REF.
ARG VERSION=
ENV FLEET_VERSION=$VERSION
ENTRYPOINT ["/provisioner"]
