# ADR-0083 — A definition may name remote MCP servers (proposed, waiting for a user)

- **Status:** Proposed (2026-11-15) for definitions, still waiting for a user. **Amended
  2026-12-14:** one fleet-wide server is built for repo and role sessions (below).
- **Date:** 2026-11-15
- **Built:** the realm server (amendment 2026-12-14); definitions nothing.
- **Would amend:** [ADR-0062](0062-defined-agents.md) §7 (the tool ceiling), [ADR-0048](0048-one-session-one-pod-one-shared-home.md) §6 ("MCP is
  local, full stop"), [ADR-0065](0065-agent-vault-and-the-definition-egress-lock.md) §5
  ("any MCP server that needs the network" breaks in a definition pod, deliberately).
- **Related:** [ADR-0062](0062-defined-agents.md) (the definition spec and its ceiling),
  [ADR-0067](0067-shared-and-private-sessions.md) §4 (the definition tool surface),
  [ADR-0075](0075-github-app-identity-and-vault-credentials.md) (credentials from the
  vault), [ADR-0082](0082-decision-cards.md) §5 (grants).

## Context

kagent (kagent-dev/kagent, v1.0.1, 2026-11-12) lets an agent use tools from a remote MCP
server. A `RemoteMCPServer` object names the server (`url`, headers from secrets, timeouts,
TLS) and lists the tools it found. An agent binds those tools with
`tools[].mcp.{server, tools[], requireApproval}`.

The fleet has nothing like it, on purpose. The agent reaches only its own pod's sidecar
and the local Playwright server (`worker/src/session.ts`, `mcpServers`). A definition pod's
egress lock lets nothing out but the vault proxy, core and DNS. An `mcp__<other>__*` call
in a definition session is denied by `definitionDecision`, because it is outside the
built-in ceiling.

This ADR was written during a 2026-11-15 review of kagent. The owner chose to record the
shape and wait: none of the five definitions (`agent-reviewer-agent-fleet`,
`dev-dream-analyst`, `dev-notes`, `opus-workspace`, `workspace-base`) has a server to name.
Opening the door with no user would loosen two accepted ADRs for nothing.

## Decision (when a user arrives)

### 1. Definitions only

The `mcpServers` field exists only in an `AgentDefinition`. Repo sessions stay as they
are. A repo pod's egress is open anyway (ADR-0075 §7), and its MCP is the repo's own
business, gated by `canUseTool`.

### 2. The spec

```yaml
mcpServers:
  - name: linear            # [a-z0-9-]+, not agent-fleet-sidecar or playwright
    url: https://mcp.linear.app/mcp
    tools: [list_issues, create_issue]   # explicit, never a wildcard
    approval: [create_issue]             # subset of tools; these ask a human
```

The loader (`core/internal/definitions/load.go`) refuses:
- a URL that is not `https`;
- a reserved or duplicate name;
- an empty `tools` list or a wildcard;
- an `approval` entry that is not in `tools`.

### 3. Credentials through the vault, never direct

The server's host is a `credentials.services` entry like any other: the vault holds the
token and the pod holds a placeholder. The MCP connection goes through the vault proxy,
and `unmatched_host_policy=deny` stays. The CiliumNetworkPolicy does not change, because
traffic already reaches the vault proxy. Unverified: Claude Code's MCP HTTP client
honours `HTTPS_PROXY` and the vault CA bundle. There is a warning precedent: Playwright MCP
starts with an empty proxy env (ADR-0065 §5). The first slice proves this before
anything else.

### 4. The tool gate

Today every `mcp__*` call outside the definition's `sidecarTools` is denied: the definition
branch of `canUseTool` sends it to `definitionDecision`, which refuses anything outside
`DEFINITION_TOOL_CEILING` (`worker/src/session.ts`). Those are the pieces that change,
with the ceiling ADR-0062 §7 states:

- **Listed and not in `approval`:** added to `allowedTools` as `mcp__<name>__<tool>` and
  allowed by `definitionDecision`.
- **In `approval`:** goes to the existing decision flow, including ADR-0082 grants.
- **Anything else on that server:** stays denied.
- The worker registers each server in `mcpServers` with `type: "http"`.

`FLEET_OWN_TOOL` (the always-allowed fleet MCP tools, repo sessions only) does not change.
A remote server's tools are never the fleet's own.

## Alternatives considered

- **A `RemoteMCPServer` object shared across definitions (kagent's shape).** Rejected for
  now. There is one operator and no sharing need, and a CRD and operator were rejected for
  now (ADR-0022, ADR-0034). A name inside the reviewed definition file is enough.
- **Remote MCP through the sidecar as a proxy.** Not needed: the vault proxy already is
  the one egress path and holds the credential.
- **Build it now.** Rejected by the owner on 2026-11-15: no named user.

## Consequences

- ADR-0048 §6 becomes "MCP is local, except servers a reviewed definition names". The
  sentence in `ARCHITECTURE.md` and `CLAUDE.md` changes with it.
- ADR-0065 §5's "deliberately breaks" list loses its MCP entry for named servers only.
- A remote server can return text that steers the agent. The tool list and the approval
  subset bound what the agent can *do* with it, not what it reads.

## The bet

A named, reviewed list of tools behind the vault keeps the definition pod's authority as
narrow as it is today. Revisit if a user needs tool discovery, which kagent reports in
`status.discoveredTools`.

## Revisit when

A definition needs a tool that only a remote MCP server provides, and the owner names it.
That definition and server are then this ADR's first slice.

## Amendment 2026-12-14: one remote server for repo and role sessions

The named user arrived, but not a definition. The ukubi realm (`https://realm.bnei.dev/mcp`,
ukubi-game plan/34 slice 5) is a world agents press and place in. ADR-0091 deletes definitions,
so nothing here touches the definitions loader, `serviceHosts` or any definition YAML.

- **Who:** every repo pod, role sessions included (FLEET_DEFINITION unset or `role:*`), and only
  when its vault is the **write** owner vault (§4 of ADR-0091 holds: an untrusted wake gets no
  write). The provisioner sets `FLEET_REALM_MCP=1` on exactly those pods; the worker registers
  `ukubi-realm` (`type: http`) on it. A file definition never gets it.
- **Credential (§3 above, as built):** `provisioner/internal/vault` adds `realm.bnei.dev` to
  `OwnerHosts()` (the router sends it to the vault) and a bearer service
  `realm.bnei.dev:443/mcp` with `UKUBI_REALM_MCP_TOKEN_FLEET` to the write owner vault only. The
  read twin passes the host through bare, so the realm answers 401. The key is **required**
  like `CLAUDE_CODE_OAUTH_TOKEN`: an optional key that vanishes and returns would narrow then
  widen the vault and end every session twice. The worker holds no token.
- **Naming:** the realm derives the `fleet-` prefix from the token; the worker's `X-Ukubi-Agent`
  header (the role, else `console`) only names within it, so the fleet cannot call itself
  `mac`. The header is stable per role, never per session.
- **Gate (§4):** a role spec's call to `mcp__ukubi-realm__*` is allowed by `fleetDecision` outside
  `plan`; a plain repo session already runs it in `auto`. It is not in `allowedTools`, so
  `canUseTool` stays the gate.
- **Amends ADR-0048 §6:** MCP is local, except this one server. **Exception to infra-bootstrap
  ADR-0093 D5** (per-caller service tokens are deleted; the realm is named a receiver): the realm
  takes a static bearer per caller class (fleet, Mac) because TokenReview needs realm code, RBAC
  and an API-server egress rule. Revisit when ADR-0093 is built.
- **Deploy effect:** adding a host to the owner vaults is a widening. The first repo-session warm
  after the provisioner rolls out revokes every session token on those vaults and deletes the live
  worker Jobs. Merge when the fleet is idle.
  Create `UKUBI_REALM_MCP_TOKEN_FLEET` in Infisical project `agent-vault`, folder `/agent-vault`,
  before the provisioner rolls out: the key is required and every write-vault warm fails without it.
- **Claude Code** must be >= 2.1.333/2.1.336 (HTTP MCP servers with no GET stream hanging, 25 s
  tool delay): the worker's SDK is 0.3.336 (Claude Code 2.1.336).
- **Unverified:** that the bundled Claude Code's HTTP MCP transport honours `HTTPS_PROXY` and the
  vault CA under bun in the worker image. If it bypasses the proxy the realm gets no token and
  answers 401: nothing leaks, the feature is just dead.
