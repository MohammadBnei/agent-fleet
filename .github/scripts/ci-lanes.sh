#!/usr/bin/env bash
# Which lanes of .github/workflows/ci.yml a change needs. Changed paths on
# stdin (one per line), `name=true|false` lines on stdout. `--all` (or an
# empty diff) turns every lane on: a push nothing can be diffed against, a
# dispatch, a re-run of a released commit.
#
# A lane runs when its own files changed, or something it reads did:
#   proto/          fans out to every Go module, buf, the dashboard (its
#                   src/gen) and islands (imports dashboard/src/gen).
#   core            also reads db/migrations (dbtest), definitions/ and
#                   packs/ (repo_test, packs), fleet-shared/ (buildguard),
#                   (repo_test), k8s/ and local/kind (config manifests,
#                   buildguard), every Dockerfile, workflow and logguard copy
#                   (buildguard), provisioner's go.mod and grpcserver.
#   provisioner     also reads k8s/.
#   islands         also builds dashboard/src.
# go.work, ci.yml and these scripts change every lane's build: all on.
# docs (all of buildguard, the packs and config guards) is on unless core
# runs (core's full test run includes them), so any Go change runs buildguard.
#
# Run it locally: git diff --name-only origin/main | .github/scripts/ci-lanes.sh
# --selftest checks the mapping on fixed paths (run by ci.yml's Lanes step).
set -euo pipefail

if [ "${1:-}" = --selftest ]; then
  self=$0 rc=0
  # expect PATH LANES: exactly these lanes on, every other off.
  expect() {
    got=$(printf '%s\n' "$1" | bash "$self" | sed -n 's/=true$//p' | sort | tr '\n' ' ')
    want=$(tr ' ' '\n' <<<"$2" | sed '/^$/d' | sort | tr '\n' ' ')
    [ "$got" = "$want" ] || { echo "ci-lanes selftest: $1 -> [$got], want [$want]"; rc=1; }
  }
  expect core/internal/sessions/store.go        'core'
  expect proto/agentfleet/v1/agent.proto        'proto core provisioner sidecar executor dashboard islands'
  expect docs/ARCHITECTURE.md                   'docs'
  expect packs/repo/PACK.md                     'core'
  expect fleet-shared/skills/change-loop/SKILL.md 'core'
  expect sidecar/internal/mcpserver/server.go   'sidecar docs'
  expect definitions/foreman.yaml               'core'
  expect worker/src/session.ts                  'worker biome docs'
  expect sidecar/Dockerfile                     'core sidecar dockerfiles'
  [ $rc -ne 0 ] || echo "ci-lanes selftest: ok"
  exit $rc
fi

lanes=(proto core provisioner sidecar executor worker dashboard islands biome foreman dockerfiles docs)

files=''
[ "${1:-}" = --all ] || files=$(cat)
if [ -z "$files" ]; then
  for l in "${lanes[@]}"; do echo "$l=true"; done
  exit 0
fi

hit() { grep -qE "$1" <<<"$files"; }
all=false
hit '^(go\.work|go\.work\.sum|\.github/workflows/ci\.yml|\.github/scripts/(ci-lanes|go-test)\.sh)$' && all=true
p=false; hit '^proto/' && p=true

lane() { # lane NAME REGEX [also-on-proto]
  if $all || { [ "${3:-}" = proto ] && $p; } || hit "$2"; then printf -v "on_$1" true; else printf -v "on_$1" false; fi
}
lane proto       '^proto/'                                                            proto
lane core        '^(core/|db/migrations/|definitions/|packs/|fleet-shared/|k8s/|local/kind/|provisioner/go\.mod$|provisioner/internal/grpcserver/|([^/]+/)*[^/]*Dockerfile$|\.github/workflows/|[^/]+/internal/logguard/)' proto
lane provisioner '^(provisioner/|k8s/)'                                               proto
lane sidecar     '^sidecar/'                                                          proto
lane executor    '^executor/'                                                         proto
lane worker      '^worker/'
lane dashboard   '^dashboard/'                                                        proto
lane islands     '^(islands/|dashboard/)'                                             proto
lane biome       '^(dashboard/|islands/|worker/|biome\.jsonc$|package\.json$|bun\.lock$)'
lane foreman     '^(foreman/|foremen/)'
lane dockerfiles '(^|/)[^/]*Dockerfile$'
# shellcheck disable=SC2154,SC2034 # set by printf -v in lane(), read by name below
if $on_core; then on_docs=false; else on_docs=true; fi

for l in "${lanes[@]}"; do v=on_$l; echo "$l=${!v}"; done
