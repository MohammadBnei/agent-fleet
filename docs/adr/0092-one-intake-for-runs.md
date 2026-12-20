# ADR-0092 — One intake for runs: an MCP for the owner, a tap for everyone else, a waiting list in core

- **Status:** Accepted (owner, 2026-12-20)
- **Date:** 2026-12-20
- **Amends:** [ADR-0048](0048-one-session-one-pod-one-shared-home.md) §2 (core gains one waiting list),
  [ADR-0066](0066-agent-service.md) §6 (a claimed `actor` grants nothing), [ADR-0070](0070-headless-invoke.md) §1 and §4
  (a full fleet accepts), [ADR-0078](0078-core-on-the-bridge.md) §3 (one run event) and §5 (the click alone is not the
  gate), [ADR-0082](0082-decision-cards.md), amendment of 2026-12-08 (infra-bootstrap needs a fresh sign-in),
  [ADR-0086](0086-rule-of-two.md) §4 and [ADR-0087](0087-alerts-reach-the-fleet-only-through-responders.md) (what the
  `open_session` card does), [ADR-0089](0089-hermes-foremen.md) §2 and
  [ADR-0091](0091-roles-and-a-repo-per-session.md) §4 (a client's `actor` no longer gives `BC`) and §5 (core keeps its live
  cap and adds waiting limits).
- **Related:** [ADR-0056](0056-the-console-gate-is-oidc-in-core.md), infra-bootstrap ADR-0060 and ADR-0066 (the bridge).

## Context

Workers are started today by `dispatch.sh` on the owner's Mac, by the foreman's stdio MCP (`foreman/fleet_mcp.py`), by
the game, and by `@dev` on a forge thread through the bridge. Each path has its own rules.

- **Identity is claimed.** A client holds one static bearer and sends an `actor` string. Core checks the string against
  a list (`core/internal/agentsvc/clients.go`) and gives write rights on a match.
- **Reach is the LAN.** `:9091` has no public route, so Claude on the web or a phone cannot call it.
- **Rules live on one laptop.** The goal check and the dispatch log are in the Mac's script. Other callers skip them.
- **A full fleet loses the request** unless the caller keeps retrying the same key. `Invoke` already creates the thread
  and leaves its claim pending (`invoke.go`); only the retry is missing.
- **Callers poll.** Core publishes `session.opened`, `turn_ended` and `ended` for every session, but none says how a run
  ended. `session.waiting` and `resumed` go out only for clients with `AnnounceSessions`.

## Owner decisions (2026-12-20)

1. A request made while the fleet is full is accepted and starts later by itself.
2. Callers are the owner and the ukubi services. Nobody else.
3. The trust letters decide a run's power: the owner's proven ask runs `BC`, a service acting alone runs `AB`.
4. Every write run needs a forge issue, for now. Free text is for read-only runs.
5. The bridge carries an event when a run finishes or needs something, so the orchestrating session learns it too.
6. The owner's tap in core starts every write run, except one asked from the owner's Mac or by the owner's forge mention.
7. A write run on infra-bootstrap needs a sign-in less than 10 minutes old.

## Decision

### 1. One intake

One function in core admits every run. It checks the caller, the trust set, the issue, the goal and duplicates, writes
the run, and answers. The doors only authenticate and translate.

| Who asks | Door | A write run |
|---|---|---|
| The owner on the Mac | MCP; `AgentService` on `:9091` until that ships | is queued at once |
| The owner in Claude on the web or phone | MCP, `https://fleet.bnei.dev/mcp` | is held until the owner's tap |
| A service: the game, the foreman | `AgentService` on `:9091` | is held until the owner's tap |
| The owner on a forge thread | mention, through the bridge | starts as today; the webhook's signature proves the login. On infra-bootstrap it is held (§2) |
| An agent: a character's `SpawnWorker`, or a `PublishEvent` hand-off that opens a new thread | in-process | is held until the owner's tap |

A read-only run needs no tap from any of them. `Open` from a `:9091` client never creates or wakes a write thread: write
goes through `Invoke`.

### 2. Identity and the tap

- **No service ever holds proof of the owner.** Passing on the owner's token was considered and rejected: it would put a
  write credential in the game and in a pod driven by a model.
- **The `actor` string stops granting anything.** Today any service bearer that sends the owner's login gets `BC`
  (`mayClaim`, used by `Invoke` and `Open`). `foreman`, `ukubi-game` and `game` lose their actors and may not answer
  gates. The `bridge` client keeps its own, but `agent:reviewer@agent-fleet` only wakes an
  existing thread; a new write thread it asks for is held. `mac` keeps its own until the old path is retired.
- **The held run.** Every write run that §1 or the infra-bootstrap rule below holds is stored with no pod and its title, body and note under one
  hash. Core files a card bound to the run id and the hash. The card shows the requester, the repo, the letters and the
  stored text as plain text, with invisible characters flagged.
- **The tap** is one idempotent update from held to queued. It does not warm a pod, so a full fleet cannot waste it. A
  changed hash, an expired run or a second tap starts nothing. A tap in the game counts, as ruled on 2026-12-08.
- **Nothing else starts a held run.** Every other warm path refuses it.
- **Infra-bootstrap:** every write run there is held, whatever its door: the Mac's, since a bearer proves no sign-in, and a
  forge mention's too. The tap needs a sign-in less than 10 minutes old. `answerCard` enforces it, since both
  `AnswerDecision` and the confirm page go through it.
- **Two names per run:** requested by and approved by. The requester gains no power over the write run.
- **The owner's Claude apps** sign in to authentik (authorization code with PKCE) through two pre-registered clients, one
  for the Mac and one for claude.ai. Core checks RS256, the exact issuer, the exact client id as audience, the expiry and
  `platform-admins`. The client id decides whether a write run is queued or held.
- **Services** keep their static bearers for now, since these no longer give write. Projected Kubernetes tokens replace
  them at the first rotation or a third in-cluster caller; the bridge already verifies such tokens.

### 3. The MCP surface

Served by core with the `mcp-go` library the sidecar already uses. The tools are `dispatch(repo, issue, note)`,
`ask(repo, question)` (read-only), `status`, `result`, `list` and `stop`. The console gate reads only the cookie
(`core/internal/auth/gate.go`), so `/mcp` gets its own bearer check ahead of it and answers 401 with
`WWW-Authenticate`. The protected-resource metadata document is the only new path open without a token. If authentik is
down, `/mcp` answers 503 and the rest of core keeps working. `/mcp` is not mounted when auth is off. No tool approves a
card, raises trust or flips a switch.

### 4. The waiting list

- **A waiting run is a session row with no pod**, plus three stored facts: its input, `queued_at` and an end reason. The
  input is not a transcript entry: a warm starts reading after the latest entry, so an early one is never delivered.
- **Starting one** is the existing path: `WarmForAppend`, then `AppendClaimed`. A goroutine of its own does it, not the
  60 s reconcile loop, whose safety sweeps must not wait on pod creation.
- **Order** is first come, first served, for every caller: a new request goes behind the waiting ones. A run that can
  never start (inactive repo, refused role) ends as failed, so it does not block the rest.
- **The console keeps one slot.** The cap is one shared count today, so waiting runs get a cap one lower.
- **Limits:** at most 20 wait and the next is refused. A run that waits 24 h expires. A held run has its own limit per
  requester and its own 24 h; the tap restarts the clock.
- **Off switch:** `intake_public` in `fleet_switches` stops new runs from `/mcp`, at admission and at start. Missing or
  unreadable means off. It does not stop a running worker.
- **Alert:** one, for a waiting list that does not move.
- **Stop** on a waiting run archives it at once. Only stamping `stop_requested_at` is not enough: the next warm clears it.
- **Recheck at start:** the issue is open and its goal is active. If not, the run is cancelled.
- **One live run per issue.** The same request returns the same run. A fix round is an explicit new attempt.

### 5. The issue is the order

The title and body are read once at dispatch, stored with the run, and given to the worker with their hash. The answer to
`dispatch` shows the same text, so the owner sees what was ordered. The worker is told that this text is the order and
does not read a newer one. Pinning matters because the forge keeps an issue's author when somebody else edits it, and a
worker with write access can probably edit issues. Core comments on the issue when a run starts, fails, expires or is
cancelled.

### 6. One run event

`dev.bnei.fleet.run.changed`, subject `fleet/run/<run id>`. State is `held`, `queued`, `running`, `needs_you`,
`done`, `failed`, `expired` or `cancelled`. `WaitForResult` returns the same states from the same function, which must learn
`queued`, `expired` (in the queue) and `cancelled`. The event carries the run id, repo, issue, caller, the caller's own
reference and a reason code. It never carries a prompt, a question or a result text: a listener fetches those from core
with its own rights. It is published from stored state with a stable id, as `sessionevents` does. Core does not know the
PR number, because workers open PRs themselves; that comes later.

- **The bridge must grant it first.** `bridge-core` may publish only `agent.`, `fleet.session.` and `fleet.card.` types
  today. The grant and the contract row ship before core does.
- **Bridge listeners:** the feed, the game, the foreman, the phone push. They use this family and not `session.waiting`,
  `resumed` or `ended` for runs.
- **The orchestrating session on the Mac** hears the same states from core. The bridge's API is in-cluster only, and each
  session would need its own subscription, which nothing cleans up. A background listener long-polls `WaitForResult`
  and prints one line when the run finishes or needs something, which wakes the session.
- **Claude on the web and the phone:** no push into a conversation is documented, so the session asks `status`.

### 7. From a finding to a change

An `AB` run never gains write through the intake; ADR-0091 §4's one raise stands. Its finding becomes a held run, with its
issue, and the tap of §2 starts it as a new `BC` run. The `open_session` card files a held run the same way and no longer starts
a session itself. This replaces, for runs, the rule that the admin's click alone is
the gate (`core/internal/dispatch/dispatch.go`). There are no standing permissions in this version.

## Alternatives

- **The bridge as the only door.** The owner would get a refusal later as an event, and proof of identity would have to
  sit in a 30-day log. Rejected.
- **The bridge holds the waiting jobs.** Delivery is head-of-line, so one waiting job blocks all events behind it, and a
  fifth Nack dead-letters in about 15 seconds. Rejected.
- **A separate gateway service.** One more deployment and one more identity hop to reach the same function. Rejected.
- **Forwarding or exchanging the owner's token.** See §2. Rejected by all four experts of the 2026-12-20 panel.
- **A bridge event that requests a run.** No service needs it yet. Postponed.

## Build order

1. **Accept when full, and tell.** Bridge grant and contract row; migration; `Invoke` answers `queued`; the starter with
   its cap, expiry and cancel; `run.changed`. `dispatch.sh` keeps its goal check, sends the pinned issue text and listens
   through core. No new public endpoint.
2. **The tap.** Held runs, the card, the switch, requester and approver on the run.
3. **Remove the claimed actor,** in its own release, so that rolling back a later step cannot reopen it. The game's
   existing `BC` threads are replaced.
4. **The MCP.** A login spike first, with the owner signing in from web, phone and terminal. Then read tools, then
   `dispatch`, with the switch off until the owner turns it on. The goal check moves into core here.
5. **Retire** the `mac` bearer, `dispatch.sh` and the LAN load balancer once the log shows 14 days without use. First
   the Mac listener moves to a wait on `/mcp`.

Forge mentions keep their own path for now, except the infra-bootstrap hold of §2, which ships in step 2. So does the
hold on runs that agents start.

## Consequences

- Core owns a queue again, in the narrowest form: one state of a session row. It is lost only with Postgres.
- `/mcp` is a new public endpoint. A fault in its token check exposes the fleet, so its tests come first.
- The forge, and from step 4 the ledger, become dependencies of dispatch. If either is down, dispatch refuses and says why.
- Until step 3 ships, a service still claims the owner by name, as today.
- One tap for each write run asked from the web, the phone, the game, the foreman or an agent, and for every one on
  infra-bootstrap.
- Software that controls the owner's signed-in browser can also tap. That risk is accepted.
