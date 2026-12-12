#!/bin/sh
# Usage: check-platforms.sh CONFIG, or check-platforms.sh --selftest.
# Refuses a config that names a platform other than api_server, cron or cli under platforms: or platform_toolsets:
# (docs/adr/0091 F3). FOREMAN_OWNER_LOGIN is the actor of every Invoke the process makes, so a chat platform's
# sender would run as the owner (BC). The entrypoint calls this only when that variable is set.
set -eu
check() {
	awk '
		/^[A-Za-z_]/ { top = ($0 ~ /^(platforms|platform_toolsets):/) ; next }
		top && /^  [A-Za-z0-9_-]+:/ { n = $1; sub(/:.*/, "", n); if (n != "api_server" && n != "cron" && n != "cli") { print n; bad = 1 } }
		END { exit bad }
	' "$1"
}
if [ "${1:-}" = "--selftest" ]; then
	t="$(mktemp)"; trap 'rm -f "$t"' EXIT
	printf 'platform_toolsets:\n  api_server: [fleet]\n  cron: [fleet]\n  cli: [fleet]\nmemory:\n  telegram: x\n' > "$t"
	check "$t" >/dev/null || { echo "selftest: allowed platforms refused" >&2; exit 1; }
	printf 'platform_toolsets:\n  api_server: [fleet]\nplatforms:\n  telegram:\n    enabled: true\n' > "$t"
	! check "$t" >/dev/null || { echo "selftest: telegram accepted" >&2; exit 1; }
	exit 0
fi
bad="$(check "$1")" || { echo "foreman config enables a platform besides api_server, cron, cli ($bad) while FOREMAN_OWNER_LOGIN is set" >&2; exit 1; }
