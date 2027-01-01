# ADR-0088 — Fleet sessions on non-Claude models through llm-gateway

- **Status:** Accepted (owner, 2026-11-23)
- **Date:** 2026-11-23
- **Amends:**
  - [ADR-0065](0065-agent-vault-and-the-definition-egress-lock.md) §4 (the credential model) and §5 (the egress lock's targets);
  - [ADR-0077](0077-claude-code-picks-the-model.md) (the model list, direct ids, a kill switch);
  - [ADR-0053](0053-the-gate-is-canusetool-not-a-rule-list.md) and [ADR-0061](0061-sessions-launch-in-auto.md) (how `auto` behaves on the gateway route).

## Context

Every session runs on Claude through the subscription OAuth token, which the vault holds. The fleet wants to run
sessions on cheaper non-Claude models (GLM, Kimi, Qwen, DeepSeek) without leaving Claude Code. The cluster already runs
llm-gateway, which speaks the Anthropic Messages API, maps ids to providers and enforces a per-key budget.

## Decision

1. **A gateway model is any model id that does not start with `claude-`.** The first set, with context tokens:
   `zai-org-glm-5` (198000), `z-ai-glm-5-3` (1000000), `kimi-k2-7-code` (256000),
   `qwen3-coder-480b-a35b-instruct-turbo` (256000), `deepseek-v4-1-flash` (1000000). The ids are the gateway's, passed
   straight to Claude Code: no mapping layer in the fleet.
2. **The route is the sidecar.** The worker's `ANTHROPIC_BASE_URL` is `http://127.0.0.1:9094`. The sidecar proxies that
   listener to `FLEET_GATEWAY_URL` (default `http://llm-gateway.llm-gateway.svc.cluster.local:8080`), unbuffered so SSE
   streams. Per request it refuses any `Origin`, drops `Authorization` and `x-api-key`, sets `x-api-key` from the cred
   Secret file `GATEWAY_KEY` (read on every request, so a rotation needs no restart), and overwrites `X-Ukubi-Session`
   and `X-Ukubi-Tag: coding`. Upstream error bodies pass through unchanged — except the answer to a request whose
   pictures were moved, which the relay closes and answers itself (below). No key: 503 with an Anthropic-format error.
   Amended 2026-12-30 (owner): the relay also moves pictures. agentgateway v1.7.0 drops an image that stands inside a
   `tool_result` when it turns Messages into chat completions and keeps one that stands directly in a user message
   (upstream [agentgateway#4754](https://github.com/agentgateway/agentgateway/issues/4754), open), so a session on a
   gateway model that opened a PNG — `Read`, a playwright screenshot — saw nothing and reported the page as blank
   (#651, #652). `sidecar/internal/gateway/pictures.go` takes each picture out of its `tool_result` and puts it right
   after the last tool result of the same user turn, which is the order chat completions asks for. What each model may
   be given was measured, not guessed: `deepseek-v4-1-flash` and `kimi-k2-7-code` read a word out of a picture and took
   10 of them in one request (11 refused, twice each), while `zai-org-glm-5`, `z-ai-glm-5-3` and
   `qwen3-coder-480b-a35b-instruct-turbo` answer 502 to the same request, so those and every unmeasured id are told in
   the picture's place that they cannot see it — a picture sent to a model that cannot take one is refused on every
   call, the whole history going again each time. Above the measured cap (8, two under it) the oldest pictures are
   replaced by a sentence, in steps of half the cap, so the start of the history changes once every few pictures and
   the prompt cache lives; a picture pasted by a person counts towards the cap and is never dropped. One
   400/413/422/502 on a request that moved pictures is answered by sending the same turn once more without them, so a
   refused picture never kills a session: that answer is closed before a byte of it reaches the client, and the client
   gets the second one. A body over 10 MiB is not rewritten at all — the pictures are lost exactly as they were before
   this file, with one line in the log. **Delete that file, and its call, when agentgateway keeps the media of a tool's
   reply and our pin has that version.**
3. **Credential (amends 0065 §4).** The key is long-lived and budget-bounded, minted per definition and one shared key
   for repo sessions (`console`). It lives in Infisical `agent-fleet-nygh` as `LLM_GATEWAY_KEY_FLEET_CONSOLE` or
   `LLM_GATEWAY_KEY_FLEET_<DEFINITION, upper, dashes to underscores>`, reaches the provisioner through `envFrom`, and the
   provisioner writes it to the pod's cred Secret, mounted into the **sidecar only**. Accepted risk: the worker can reach
   the loopback listener and so spend the key, exactly as it can reach the vault token's router. **The budget is the
   only boundary.** The shared console key means one runaway repo session can starve the others; that is accepted for now.
   Amended 2026-11-24 (owner): a definition with no key of its own may use one shared key,
   `LLM_GATEWAY_KEY_FLEET_DEFINITIONS` (the definitions loader reserves the name `definitions`, as it does `console`).
   The provisioner gives a definition pod the shared key only when core's create request says so, and core says so
   only when the session row's model is a gateway id; a definition pod on a Claude model never holds it, and a
   definition pod never gets the console key. The provisioner reports the NAMES of the keys it holds (never values) in
   `GetVersion`, so the console can refuse a gateway model that no key could serve.
   Amended 2026-12-07 (owner, ADR-0090 §3): core also asks for the shared key when the pinned spec grants `run_code`,
   so `llm_query` works in a Claude-model session; the model route is unchanged.
4. **Egress (amends 0065 §5).** The definition egress lock gains llm-gateway pods on port 4000 (Cilium judges after
   the Service DNAT) and the DNS name `llm-gateway.llm-gateway.svc.cluster.local`. Nothing else opens.
5. **Kill switch (amends 0077).** Core's `FLEET_GATEWAY_MODELS=on` enables gateway ids; anything else, the default, is
   off: the model list hides them and create, warm and model switch refuse them with
   "gateway models are disabled (FLEET_GATEWAY_MODELS)".
6. **`auto` on the gateway route (amends 0053, 0061).** The SDK's own `auto` classifier is Claude's and is not trusted
   with another model's output. The route uses the SDK default mode with the fleet's own allow. Amended (owner,
   2026-11-24): in a repo session that allow is the Claude route's: everything runs except `rm`, `sudo` and a plan
   approval, which ask. It replaces parking `FLEET_ASK_RULES` and denying `rm`/`sudo`. No classifier runs behind it on
   this route; an owner who wants prompts leaves `auto`, which takes effect on the next call. Definition sessions are
   unchanged. A fuller treatment is a later deep dive.
7. **Switching.** Repo sessions only, by a locked teardown and a resume on the new model; the transcript records the
   switch. Definitions change model by a reviewed `model.default` PR. Amended 2026-11-24 (owner): an admin may also
   pick a definition's model in the console (Settings, Agents). The pick is one row per definition name
   (`definition_model_overrides`, migration 000043) and is read when a NEW session is created and when a stopped
   standing session restarts; a running session never changes model, and `SetSessionModel` still refuses definition
   sessions. The file stays the bound: the pick must be in the fleet's model ceiling and in the definition's
   `model.allow`, and a stored pick that later falls outside is ignored for new sessions and shown with the reason.
   A gateway pick is also refused while `FLEET_GATEWAY_MODELS` is off or when neither the definition's own key nor the
   shared key exists. **No fallback:** a gateway failure fails the
   turn, it never retries on Claude, so a cost or data-handling choice is never silently reversed.
8. **Early compaction (proposed 2027-01-01).** Every gateway session gets a compaction window of 150,000 tokens, whatever
   the model could hold (`CLAUDE_CODE_AUTO_COMPACT_WINDOW` in `gatewayEnv`); the summary starts somewhat before that, seen
   between 116,000 and 135,000. Before, a model of a million tokens was never summarized: contexts grew to 630,000, sent
   again with each call and paid in full whenever the provider's cache missed. After each summary a `SessionStart` hook
   gives the session's first message back (`worker/src/order.ts`), because the summary drops its words: fenced, with no more
   authority than it had, and cut at 9,000 characters. The hook is not for a standing character, whose first message is
   no order, nor for a subagent, whose task is another.

## Consequences

- Prices are an input to the stats, to be verified before they are trusted.
- A non-Claude model runs agent loops less reliably; the model's thumbs and scores (a later slice) are how that shows.
- Onboarding a definition is a runbook, not a flag: [gateway-onboard-definition](../runbooks/gateway-onboard-definition.md).
