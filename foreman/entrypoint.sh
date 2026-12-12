#!/bin/sh
# The foreman's start (docs/adr/0089 §1, §3). Runs as uid 10000 (Hermes's gateway user); the init container has
# already made /opt/data owned by 10000 with mode 0755, which Hermes refuses to run without.
#
# - Every profile's config.yaml and SOUL.md are overwritten from the image on each start, so nothing the agent
#   writes to them survives a restart. Memory (memories/, state.db) stays on the PVC.
# - Secrets are files under /run/secrets/foreman (never env). Each profile's .env is rendered into a memory-backed
#   emptyDir and symlinked, so no secret lands on the PVC.
set -eu
umask 077
DATA=/opt/data
SECRETS=/run/secrets/foreman
ENVDIR=/run/foreman-env
GATEWAY_URL=http://llm-gateway.llm-gateway.svc.cluster.local:8080/v1
secret() { tr -d '\n' < "$SECRETS/$1"; }

gwkey="$(secret LLM_GATEWAY_KEY)"
[ -n "$gwkey" ] || { echo "LLM_GATEWAY_KEY is empty" >&2; exit 1; }
apikey="$(secret API_SERVER_KEY)"

# The actor an Invoke carries (docs/adr/0091 step 5b), fixed per gateway process: the owner's login from
# FOREMAN_OWNER_LOGIN (k8s/foreman/deployment.yaml), or none, which core runs AB after step 5c.
wake_actor="${FOREMAN_OWNER_LOGIN:-}"
case "$wake_actor" in *[!A-Za-z0-9_.-]*) echo "FOREMAN_OWNER_LOGIN has characters outside [A-Za-z0-9_.-]" >&2; exit 1;; esac
# The owner actor is process-wide: any other platform would hand the owner's trust to its senders (ADR-0091 F3).
[ -z "$wake_actor" ] || /foreman/check-platforms.sh /foreman/config.yaml

profile() { # dir soul
	mkdir -p "$1"
	sed "s|@WAKE_ACTOR@|$wake_actor|" /foreman/config.yaml > "$1/config.yaml"
	cp "$2" "$1/SOUL.md"
	envfile="$ENVDIR/$(echo "$1" | tr / _).env"
	# The API key goes into every profile: /p/<village>/ checks the key of that village's profile.
	# Same URL as model.base_url in config.yaml: Hermes sends OPENAI_API_KEY only to the OPENAI_BASE_URL it is paired with.
	printf 'OPENAI_BASE_URL=%s\nOPENAI_API_KEY=%s\nAPI_SERVER_KEY=%s\n' "$GATEWAY_URL" "$gwkey" "$apikey" > "$envfile"
	ln -sf "$envfile" "$1/.env"
}

# The default profile serves the API for every village profile (/p/<village>/v1/...). It has no persona of its own.
profile "$DATA" /foreman/default-SOUL.md
printf 'API_SERVER_ENABLED=true\nAPI_SERVER_HOST=0.0.0.0\nAPI_SERVER_PORT=8642\n' >> "$ENVDIR/_opt_data.env"

# A village removed from the image loses its profile: an old config (an older allow-list) and a dangling .env must
# not keep serving. Its memory goes with it; the village's history is in git and the fleet.
for dir in "$DATA"/profiles/*/; do
	[ -d "$dir" ] || continue
	[ -f "/foremen/$(basename "$dir")/SOUL.md" ] || rm -rf "$dir"
done

for soul in /foremen/*/SOUL.md; do
	village="$(basename "$(dirname "$soul")")"
	profile "$DATA/profiles/$village" "$soul"
done

export HERMES_HOME="$DATA"
# Not the image's /usr/bin/tini: it hands over to s6, which needs root. The pod sets shareProcessNamespace, so
# the pause container is PID 1 and reaps the MCP servers' orphans.
exec /opt/hermes/bin/hermes gateway run
