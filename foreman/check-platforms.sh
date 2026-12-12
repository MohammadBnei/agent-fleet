#!/bin/sh
# Usage: check-platforms.sh CONFIG, or check-platforms.sh --selftest.
# Refuses to go on when a chat platform could run beside the owner actor (docs/adr/0091 F3): FOREMAN_OWNER_LOGIN is the
# actor of every Invoke the process makes, so a platform's sender would run as the owner (BC). The entrypoint calls this
# only when that variable is set. Two doors, both checked:
#  - CONFIG names a platform besides api_server, cron or cli under platforms: or platform_toolsets: (parsed with the
#    image's ruamel.yaml, so flow style and any indent are read; no parser = refuse);
#  - the environment holds a chat platform's variables (Hermes starts a platform from its token alone).
set -eu
PY="${FOREMAN_PYTHON:-/opt/hermes/.venv/bin/python3}"
ENV_RE='^(TELEGRAM|DISCORD|SLACK|WHATSAPP|SIGNAL|MATRIX|MATTERMOST|EMAIL)_'

check_config() {
	"$PY" - "$1" <<'EOF'
import sys
from ruamel.yaml import YAML
ok = {"api_server", "cron", "cli"}
doc = YAML(typ="safe").load(open(sys.argv[1])) or {}
bad = []
for section in ("platforms", "platform_toolsets"):
	v = doc.get(section) or {}
	if not isinstance(v, dict):
		bad.append(section)
		continue
	bad += [str(k) for k in v if k not in ok]
if bad:
	print(" ".join(sorted(set(bad))))
	sys.exit(1)
EOF
}

check() { # config
	if ! "$PY" -c 'import ruamel.yaml' 2>/dev/null; then echo "no yaml parser at $PY: cannot check the config" >&2; return 1; fi
	bad="$(check_config "$1")" || { echo "foreman config enables a platform besides api_server, cron, cli: $bad" >&2; return 1; }
	if env | grep -Eq "$ENV_RE"; then echo "the environment holds a chat platform's variables" >&2; return 1; fi
}

if [ "${1:-}" = "--selftest" ]; then
	t="$(mktemp)"; trap 'rm -f "$t"' EXIT
	ok() { printf '%b' "$1" > "$t"; check "$t" 2>/dev/null || { echo "selftest: refused a good config: $1" >&2; exit 1; }; }
	no() { printf '%b' "$1" > "$t"; ! check "$t" 2>/dev/null || { echo "selftest: accepted a bad config: $1" >&2; exit 1; }; }
	ok 'platform_toolsets:\n  api_server: [fleet]\n  cron: [fleet]\n  cli: [fleet]\nmemory:\n  telegram: x\n'
	no 'platform_toolsets:\n  api_server: [fleet]\nplatforms:\n  telegram:\n    enabled: true\n'
	no 'platform_toolsets: {api_server: [fleet], telegram: [fleet]}\n'
	no 'platforms:\n    discord:\n        enabled: true\n'
	no 'platforms: [telegram]\n'
	printf 'platform_toolsets:\n  api_server: [fleet]\n' > "$t"
	! env TELEGRAM_BOT_TOKEN=x "$0" "$t" 2>/dev/null || { echo "selftest: accepted a platform token" >&2; exit 1; }
	exit 0
fi
check "$1"
