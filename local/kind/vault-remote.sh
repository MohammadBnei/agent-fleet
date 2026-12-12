# Runs inside the agent-vault-local pod (sh -s), fed by vault-bootstrap.sh after an "OWN=<password>" line.
# Its own file because a heredoc with case patterns inside $(...) breaks bash 3.2 (macOS).
set -eu
A=http://127.0.0.1:14321
E=agent-vault-owner@local
export HOME="$(mktemp -d)"
S="$HOME/.agent-vault/session.json"
trap 'rm -rf "$HOME"' EXIT
tok() { sed -n 's/.*"token":"\([^"]*\)".*/\1/p' "$S" 2>/dev/null || true; }
st=$(wget -qO- "$A/v1/status")
case "$st" in
  *'"initialized":false'*)
    printf %s "$OWN" | agent-vault auth register --address "$A" --email "$E" --password-stdin >/dev/null ;;
esac
[ -s "$S" ] || printf %s "$OWN" | agent-vault auth login --address "$A" --email "$E" --password-stdin >/dev/null
agent-vault owner config set --invite-only >/dev/null
if wget -qO- --header "Authorization: Bearer $(tok)" "$A/v1/agents/fleet-provisioner" >/dev/null 2>&1; then
  agent-vault agent rotate fleet-provisioner --token-only
else
  agent-vault agent create fleet-provisioner --role member --token-only
fi
