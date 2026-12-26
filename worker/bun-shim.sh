#!/bin/sh
# The image's `bun` (and `bunx`): runs the Bun version the repository in the
# current directory names, and the image's own Bun when it names none.
#
# The image carries whatever Bun `oven/bun:1` was on build day. A repository
# pins its own (the same pin its CI uses), and a newer minor changes behaviour:
# two tests that pass on the pinned 1.4.x failed on 1.5.0 in a worker, and
# a dist built with another minor reorders its chunks. So the pin wins.
#
# The nearest file going up from the current directory decides, first match:
#   package.json   "packageManager": "bun@<version>"
#   .tool-versions a line "bun <version>"
#   .bun-version   the version alone
# Nothing here knows any repository. Go needs no counterpart: go.mod's
# toolchain line already selects the Go (GOTOOLCHAIN=auto).
#
# The pinned build comes from the npm package @oven/bun-linux-<arch>, once per
# session, into FLEET_BUN_CACHE. Every failure (no network, unknown version) falls
# back to the image's Bun with a line on stderr: a pin that cannot be fetched
# must not stop a session.
real="${FLEET_BUN_REAL:-/usr/local/lib/fleet/bun-real}"
cache="${FLEET_BUN_CACHE:-${XDG_CACHE_HOME:-${HOME:-/tmp}/.cache}/fleet-bun}"

want=""
dir="$PWD"
while :; do
  if [ -f "$dir/package.json" ]; then
    want="$(sed -n 's/.*"packageManager"[[:space:]]*:[[:space:]]*"bun@\([0-9][0-9.]*\).*/\1/p' "$dir/package.json" | head -n 1)"
  fi
  if [ -z "$want" ] && [ -f "$dir/.tool-versions" ]; then
    want="$(sed -n 's/^bun[[:space:]][[:space:]]*v\{0,1\}\([0-9][0-9.]*\).*/\1/p' "$dir/.tool-versions" | head -n 1)"
  fi
  if [ -z "$want" ] && [ -f "$dir/.bun-version" ]; then
    want="$(sed -n 's/^v\{0,1\}\([0-9][0-9.]*\).*/\1/p' "$dir/.bun-version" | head -n 1)"
  fi
  [ -n "$want" ] && break
  [ "$dir" = "/" ] && break
  dir="$(dirname "$dir")"
done

# bunx is a link to this file: it is `bun x`.
case "$(basename "$0")" in
  bunx) set -- x "$@" ;;
esac

if [ -z "$want" ] || [ "$want" = "$("$real" --version 2>/dev/null)" ]; then
  exec "$real" "$@"
fi

# The baseline build, like the image's own: the plain one needs AVX2.
case "$(uname -m)" in
  aarch64|arm64) pkg=bun-linux-aarch64 ;;
  *) pkg=bun-linux-x64-baseline ;;
esac
bin="$cache/$want/node_modules/@oven/$pkg/bin/bun"
if [ ! -x "$bin" ]; then
  tmp="$cache/.tmp.$$"
  tmpbin="$tmp/node_modules/@oven/$pkg/bin/bun"
  # Built where nobody else runs it, checked, then moved in. A build another
  # process finished meanwhile stays: it may be running.
  if mkdir -p "$tmp" \
    && printf '{}' > "$tmp/package.json" \
    && (cd "$tmp" && "$real" add --silent "@oven/$pkg@$want" >&2 </dev/null) \
    && [ -x "$tmpbin" ] \
    && got="$("$tmpbin" --version 2>/dev/null)" \
    && { case "$want" in *.*.*) [ "$got" = "$want" ] ;; *) [ -n "$got" ] ;; esac; }; then
    [ -x "$bin" ] || mv "$tmp" "$cache/$want"
    rm -rf "$tmp"
  else
    rm -rf "$tmp"
    echo "bun: the repository names bun $want and it could not be fetched; using the image's bun" >&2
    exec "$real" "$@"
  fi
fi
exec "$bin" "$@"
