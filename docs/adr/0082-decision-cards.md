# ADR-0082 — Decision cards: only an explicit address wakes an agent, and the owner decides on cards

- **Status:** Accepted (owner-approved 2026-10-28; taint dropped and every decision made one non-blocking kind by the owner 2026-10-29).
  Amended by [ADR-0086](0086-rule-of-two.md) (2026-11-21, D3, D7): on Forgejo, `ukubi-review`'s approval is the only
  agent approval that counts, its token stays with the provisioner, and agents merge after a fleet review on §5's
  paths too, under probation once its controls are live (§9, §11).
  *Proposed amendment 2026-12-03 (see "Amendment 2026-12-03" below; waiting for the owner): the owner-only entity
  calls join the surface's call list (§7).*
  *Amendment 2026-12-12 (see "Amendment 2026-12-12" below; owner ruling "Amend both"): the owner's surface gets
  the core roster read (W5) and thread read, watch and post on threads owned by `client:ukubi-game` (W6) (§7).*
  *Proposed amendment 2026-11-23 in [ADR-0086](0086-rule-of-two.md) (waiting for the owner): a card on an alert
  subject turns stale when its alert resolves, and the game answers core's card verbs through core's card frame, the
  one response an admin origin may frame (§5, §7).*
- **Built:** rollout slice 1 in `core/internal/dispatch` (`gate`, `addresses`, `Render`, `oneLine`): the address-only
  wake, the bot's own events dropped, and an unaddressed GitHub event on a subject with no open thread acked and dropped
  (no proposal; alerts and hand-offs keep theirs). Slice 2's first PR:
  the `decisions` store (`core/internal/decisions`, migration 000023), written from each transcript append's own
  transaction, and the read API (`ListDecisions`, `GetDecision`, `WatchDecisions`; an admin sees every open
  session's decisions). Slice 2's second PR: `decisions.Answer`, one path per kind, behind `AnswerDecision` and the
  existing answer RPCs (AgentService's and DashboardService's), and one-time grants: an allow of a grantable
  permission request names its decision as `decisionId` (never `grant`), and `CoreService.ConsumeGrant` spends it
  once, matched on the session, tool and canonical input; archiving withdraws open decisions and unused grants. A plan
  approval switches only to a mode the answer names. Slice 2's third PR, "nothing blocks": a new worker stamps its
  `permission_request` `"nb": 1`, and only stamped requests change. A stamped permission with a canonical input is
  grantable from its insert; the sidecar's `POST /grant/consume` spends a grant; core asks each stamped call once
  (the same tool and canonical input while open returns its seq) and a new stamped plan supersedes the open one.
  `ReserveSlot`'s stale-close, the idle sweep's guard and the no-warm answer apply to unstamped requests only; a
  stamped permission or plan answer warms, then appends. `DECISION_WAIT_MS` (default 45 s, at most 10 min) reaches the
  worker as `GetSession.decision_wait_ms`; `AskUserQuestion` holds the shorter of it and the sidecar's 45 s, whose MCP
  deadline is unchanged until a live test, and its pending reply names the decision. Blocked never overrides a working
  liveness, and `prompt_agent` reaches a session with an open decision. The retention sweep withdraws a swept
  session's decisions and unused grants; an interrupt or abort withdraws nothing, but marks an open decision
  `interrupted` (read time), and `AnswerDecision`'s `withdraw` (owner or admin) closes one, appending nothing.
  Slice 2's fourth PR, cards: `CoreService.DraftCard` (the sidecar's `draft_card`, granted per definition like
  `publish_event`) appends a `card` entry that only core writes (`SendMessage` refuses one), and the decisions hook
  (migration 000025) checks it again, takes who drafted it, the definition and a 7-day expiry from the session, keeps
  one open card per subject (an older one turns stale) and refuses an agent's eleventh card in 24 hours per definition
  (`core.card_budget`; core's own cards are exempt). Only a human answers a card, an admin through `AnswerDecision`
  with one option or, where the card allows, their own words; an expired or stale card refuses the answer
  (`agent.decision_expired`/`agent.decision_stale`) and does nothing. A handoff warms the writer, then appends the
  answer; a writer that cannot resume gets the answer recorded and "not delivered". `close_threads` (irreversible,
  PR or issue only) appends, then archives every open thread on the subject. The fleet's close of a PR it did not
  merge into the default branch closes nothing: it drafts core's card in the oldest open thread on the PR. The
  console shows a card in the deck, nothing pre-selected, and an irreversible option takes a second click
- **Built (slice 3):** taint removed end to end, as §3 now reads: no gate and no label; migration 000026; the
  `Thread.tainted`, `Entry.untrusted` and `OpenRequest.tainted` fields deprecated and unused; `Open`'s request hash
  keeps the old flag's slot as `"false"`, so claims made before keep matching.
- **Built (slice 4):** §12 in ukubi-bridge #19: `actor_trusted` and `thread_owned` replace `trusted` (field 10
  removed), the bus carries `pull_request.labeled`, `issues.opened` and `issues.labeled`, and the bridge's log upgrades
  itself (a trusted event gets both facts, an untrusted one neither, so a retained event renders as before). Core reads
  `actor_trusted` for an agent hand-off's wake and the actor line, and `thread_owned` for whether a waking message
  carries the subject's title. Only core (privileged) sets `actor_trusted` on Publish; nobody sets `thread_owned`. The
  head repo is only in `pull_request` and `pull_request_review` payloads, so a comment on a fork PR can read owned; its
  one consumer, the title, is the author's own text either way. The webhook needs Issues and Pull requests events.
- **Built (slice 5):** the agent reviewer, §9 and §11 as amended: `agent-reviewer` addresses a definition
  `agent-reviewer-<x>` whose credentials name the event's repo; a hand-off wakes only a definition its text @mentions,
  never its publisher; `actors.allow` takes `agent:<definition>`; `git.mode: none` with `VaultSpec.read_only` (a
  read-only token); the sidecar's `submit_review` → `CoreService.SubmitReview` → `ProvisionerService.PostReview`,
  which posts the review and the `agent-review` status. First reviewer: `definitions/agent-reviewer-agent-fleet.yaml`,
  opened by the `bridge` client. Rulesets requiring `agent-review` are not set yet.
- **Built (slice 6):** surfaces, §6 and §7 as amended: `FLEET_ADMIN_ORIGINS` (exact origins) is CORS-allowed on
  AgentService and marks a call `Principal.Surface` (lists, gets, watches and answers cards only); a surface answers a
  reversible "yes" option in place, anything else gets `agent.decision_confirm_required` with core's confirm URL.
  *(Superseded 2026-12-08: a surface answers every option in place, see the last amendment.)*
  `core/internal/confirm` serves `/decisions/confirm` behind the gate: core renders the stored option, needs a sign-in
  under 10 minutes old (login `reauth=1`: `prompt=login`, `max_age=0`, the ID token's `auth_time` in the cookie's
  `a`), and answers on a signed same-origin POST through `agentsvc.ConfirmCard`, then returns to an admin origin.
  The game's in-place answering is a later ukubi-game PR. *(Proposed amendment 2026-11-23, ADR-0086 E1: for write
  cards, that PR embeds core's card frame.)*
- **Built (slice 7, PR A):** every kind is a card, §5's note: `decisions.CardView` is a card's own payload or the
  view core builds for a question, permission or plan (`Card.detail`, field 8, holds the full request), on every
  `Decision.card`. `AnswerDecision` maps a card-answering principal's `option_id` or own words on another kind onto
  that kind's own answer, and the confirm page and `ConfirmCard` take any kind with a view, showing `detail`. A
  surface naming no kinds still reads cards only (`WatchDecisions` has no kinds field, so it stays cards only).
- **Date:** 2026-10-28
- **Supersedes:** [ADR-0079](0079-provenance-ledger.md) (provenance ledger, never built)
- **Amends:** [ADR-0067](0067-shared-and-private-sessions.md) §3 (no taint),
  [ADR-0071](0071-events-reach-sessions-through-the-bridge.md) §4 (routing is not a wake), §6 (the gate), §7 (no
  taint), [ADR-0072](0072-approval-gated-executor.md) §5 (no taint warning; approvals are cards),
  [ADR-0078](0078-core-on-the-bridge.md) §5 (the gate, closing) and §8 (the echo, the trust bit); bridge ADR-0060 §6
  (one `trusted` bit becomes two facts)
- **Related:** [ADR-0029](0029-sessions-not-tasks-permission-prompt-not-approval-gate.md),
  [ADR-0043](0043-one-decision-surface.md), [ADR-0053](0053-the-gate-is-canusetool-not-a-rule-list.md),
  [ADR-0064](0064-definition-pod-profile.md), [ADR-0066](0066-agent-service.md), [ADR-0068](0068-islands.md),
  [ADR-0075](0075-github-app-identity-and-vault-credentials.md), [ADR-0081](0081-error-keys-in-proto-errors-traced.md)

## Context

This is the baseline for all agentic work: agents draft decisions, and the owner decides with exactly the right
information in front of him. ADR-0079 tried to make the fleet's own GitHub echoes trustworthy with a ledger of every
write. It was heavy, automatic by default, and still rested on matching bot events. What the code does today:

- **The wake is trust, not address.** `dispatch.gate` wakes on any trusted `human` event whose login is in
  `actors.allow`, on any thread `route` sends it to through `owns` or `subscribes`. `Render` quotes the PR body or
  comment into the waking message, and `oneLine` strips control characters but not bidi or zero-width ones.
- **Taint is half a mechanism.** Core marks a thread tainted when it holds an untrusted or context-only entry
  (`Open`, `sessions.Store.Tainted`). `Publish` then sends the session's hand-offs as untrusted, and the island hands
  a tainted thread to admins only (ADR-0067 §3). The worker never reads it. Enforcing it fully (slice 1 of this ADR's
  first draft, #341: a tainted session may only read) made any `gh`, `curl` or browser read cage a session for good,
  its own CI checks included.
- **Decisions are scattered.** Permission asks pin a pod; plan approval, event proposals (`FoldEvent`) and ADR-0072's
  executor rows are separate shapes. `Principal.Admin()` requires `Origin == ""`, so an island is never admin.
  Core sends `frame-ancestors 'none'`.

## Decision

1. **Wake: only an explicit address wakes an agent.**
   - A GitHub label whose sender is the T0 login, or `@<definition>` in a T0-written comment or body, outside `>`
     quotes and code blocks; a fleet `PublishEvent`; a console or island open (T0 by sign-in).
   - `owns` and `subscribes` only route: what they match arrives as context, never as a wake. An event type alone
     never wakes.
   - The fleet bot's own GitHub events never wake: they are acked and dropped. That covers self-echo and
     `synchronize`/`reopened`.
2. **Who may wake.**
   - **T0**, the owner: the `actors.allow` GitHub login, and console or island platform-admins.
   - **T1**: any fleet session, through `PublishEvent`.
   - **T2**: a stranger in our repo. **T3**: anything in a foreign repo.
   - T2 and T3 never wake, and their @mentions are inert. Their text reaches an agent only as context of work T0 or
     T1 started, labelled with its author. An unowned subject (a stranger's or a fork's PR or issue) arrives with its
     title, body and diff as context even when T0 addressed it: the wake message holds only T0 bytes plus references.
3. **No taint (owner, 2026-10-29).** What a session reads changes nothing about what it may do or whom it may wake.
   - Sessions keep today's tools and modes: `auto` answers everything but `rm`/`sudo` (ADR-0053); `gh`, `curl`,
     `wget`, `git fetch`, `WebFetch`, `WebSearch` and the browser stay available.
   - An entry keeps its author and actor, which say who wrote it. No trust label is kept (owner, 2026-11-02: "not
     truly securing anything but will be really annoying"): migration 000026 drops `transcript.untrusted`,
     `proposals.tainted` and `dispatch_decisions.tainted`, and a proposal's title loses its " (untrusted)" suffix.
   - Core's taint goes: `Open`'s `tainted` (deprecated on the wire, ignored: `wake` alone decides),
     `sessions.Store.Tainted` and `Thread.tainted`, `Entry.untrusted`, the island's admin-only tainted thread
     (ADR-0067 §3) and ADR-0072's tainted-step warning.
   - `Publish`'s trust is the cause's (owner, 2026-11-02): a hand-off is trusted, and may wake, when a bridge event
     caused the session, whatever the session has read since. A session nothing caused (one a person opened)
     publishes untrusted, and its hand-off files a proposal instead of waking.
   - What bounds a stranger's words: they never start work (§1, §2), a card option carries only its bound effect
     (§6), and the default branch moves only through the merge right (§9) or an owner card.
4. **An agent drafts a card when the choice is the owner's**: a stranger's PR, a step outside its mandate, a
   decision with real options. It uses a `draft_card` sidecar tool. A card is one kind of decision (§5): the others are a session's question,
   permission request and plan approval, and none of them blocks (§5).
5. **The card** is a durable question entry in the proposals inbox, never a `permission_request`, so it never pins a
   pod.

   | Field | Filled by |
   |---|---|
   | `id`, `state` (`open` \| `answered` \| `expired` \| `stale`), `expires_at` | core |
   | `writer {definition, session}`, `subject {repo (full `owner/name`), kind (`pr` \| `issue` \| `alert` \| `repo`), number (none for `repo`), url}` | core |
   | `ask`: at most 280 chars | agent claim |
   | `pinned {head_sha, sources [{object_id, sha256}], open/closed}` | core |
   | `outside_inputs [{author, tier, object_id, url, text}]`, verbatim | core |
   | `verified [{fact, value, checked_at}]`: CI status, diff stats, PR author, head repo | core |
   | `options` [2..3] `{id, label (≤ 80 chars, agent claim), effect {verb, repo, number, head_sha, path?}, reversible yes\|partial\|no, recommended}` | agent, effect checked by core |
   | `write_own: bool` | agent |
   | `answered_at`, `answered_by`, `answer {option_id \| own_text}`; kept after the card closes | core |

   Lengths are bounded in the proto, so every surface can rely on them: `ask` 280, `label` 80, `outside_inputs.text`
   2,000 (longer is cut, and the card says so, with the source's url).

   **API** (`AgentService`): `ListDecisions` filters by state (any set of the four), `subject.repo`, newest first, paged;
   answered, expired and stale cards stay listable as history. `GetDecision`; `AnswerDecision {card_id, option_id |
   own_text}`; `WatchDecisions`, a stream that sends each changed card id and a list version, so surfaces never poll.

   **One decision, never blocking (owner, 2026-10-29).** "The decision deck is a global sink between agent and
   human." To the owner every kind is the same: a direction the work waits on, possibly until he has time.
   - **One interface.** In core, `Decision` is one Go interface that the four kinds implement: `question`,
     `permission`, `plan` (approval) and `card`. There is one store, one deck, one LED count (open decisions),
     and one API: the methods above are `ListDecisions`, `GetDecision`, `AnswerDecision` and `WatchDecisions`,
     filtering by `kind` as well. The fields in the table are the common shape; `options` and `pinned` apply only
     where they mean something (a question's choices are its options).
   - **Nothing blocks.** The asking side waits `DECISION_WAIT` (default 45 s, configurable up to 10 min), then
     gets "pending, decision <id>" and carries on with what does not need the answer, or ends its turn. This is the
     question pattern of ADR-0050 and ADR-0058, made general. A parked session holds no pod.
   - **An answer is a message.** Whenever it comes, core appends it to the session (warm then append), which
     wakes a parked session. A question's answer is its text or choice. A plan approval moves the session out of
     plan mode. A permission approval records a one-time grant bound to the session and the exact tool input:
     the agent retries, and the gate lets that one call through, once. A denial arrives as a message too.
   - **Every kind is a card** (slice 7). Core builds a card view over a question, permission or plan, so one
     card renderer answers all four; the answer still takes that kind's path. v1 limits: a question gets options
     (`q1`..`q3`) only when it is one question of 2 to 3 options, not multiSelect, and is otherwise answered in
     the owner's own words; a plan's approve switches no mode (the mode choice stays the console's); a
     permission offers allow only when grantable or unstamped (its pod still waits), deny always.
   - **A card's answer runs its bound effect** (§6) instead of reaching a session.
   - **Nothing goes stale behind the owner's back.** The warm-time closing of unanswered requests goes. A decision
     closes when answered, withdrawn (its session archived, or the agent withdraws it), stale (§6, pinned state
     moved) or, for a card only, at `expires_at`. *(Proposed amendment 2026-11-23, ADR-0086 E5: a card on an
     `alert/<groupKey>` subject also turns stale when that alert resolves, with a note in its thread.)*
   - **Waits over 45 s:** the worker's gate waits on a plain timer. An MCP tool's wait (`AskUserQuestion`) is
     bounded by the agent's MCP client deadline (60 s today, see `blockingWaitMs`), so a longer `DECISION_WAIT`
     needs that deadline raised to match; the build verifies it live before the default moves.

   Rendering: plain text, every href shown, bidi and zero-width characters stripped, lengths bounded, agent text
   labelled "agent claim" and set apart from what core filled, the recommendation marked but never pre-selected. On a
   phone: the ask, 2–3 buttons, an "N outside inputs" chip and a stale badge.
6. **Choosing.**
   - An option authorizes only its bound effect. Core runs the effect, or hands it to the writer's thread as a T0
     message from a fixed template: "owner chose option k of card c: <effect>".
   - Agent prose passed on stays labelled "agent claim, owner-chosen", never the owner's words. Only write-your-own
     text is T0.
   - Core re-checks the pinned state when the owner answers and again at hand-off. On a mismatch the card goes stale
     and must be re-drafted.
   - Error keys (ADR-0081): `agent.decision_stale`, `agent.decision_expired`, `agent.decision_confirm_required`.
     *(Amended, slice 6: `fresh_auth_required` is folded into the confirm page, which asks for the fresh sign-in.)*
7. **Answering.**
   - Only `Admin()` answers: in the console or in another of our app surfaces (the mountain 3D game),
     provided the answer call goes from the browser straight to core under core's own OIDC session, never through
     another app's server or credential.
   - *(Amended, slice 6, owner 2026-11-04.)* Surfaces are only the origins in `FLEET_ADMIN_ORIGINS`
     (`https://game.bnei.dev`), exact origins, never merged with `embed.origins` and checked before them. Islands stay
     member-only: they show cards read-only and link to the console.
   - A surface calls the card methods cross-origin with credentials, and only those (list, get, watch, answer).
     *(Amended 2026-11-17 by [ADR-0084](0084-long-lived-agents.md): the surface list also holds `PostToCharacter`,
     `WatchSpeech` and the character API. Proposed 2026-12-03: and the entity calls, see the amendment at the end.)* A
     script injected into it can click whatever it draws, so only an option that is reversible "yes" is answered in
     place. Any other option, and any answer in the owner's own words, is refused with
     `agent.decision_confirm_required`, carrying core's confirm URL (`/decisions/confirm?id&option&v`, and
     `own_text`, which the page shows read-only and answers exactly).
   - The confirm page is core's, Go-rendered at that one path, top level only (`frame-ancestors 'none'`, as every
     response): it shows the option and effect from the stored card, never answers on GET, and answers on a POST
     with a signed token, `Origin` core's own. It needs a sign-in under 10 minutes old, else it links (top level) to
     login with `reauth=1` (`prompt=login`, `max_age=0`); the callback then requires the ID token's `auth_time` within
     2 minutes and fails closed without it, and the session keeps `auth_time`, never the time of the callback.
     Afterwards it returns to a URL on one of the admin origins, exactly.
   - Creating a card sends a notification. An expired card closes as "no action": ignoring never approves.
   - *(Proposed amendment 2026-11-23, ADR-0086 E1 to E3: an admin origin may frame core's `/decisions/card`, which
     renders and answers like the confirm page under a sign-in under 30 minutes old; every other response keeps
     `frame-ancestors 'none'`.)*
8. **Load.**
   - At most one open card per subject; later inputs fold into it (`FoldEvent`).
   - A daily card budget per definition, with a digest card for the overflow. Cards count toward the thread's wake cap
     (`MaxAgentWakes`).
   - "Close threads" and ADR-0072 executor approvals become cards.
9. **Merge right.**
   - Approval by a fleet review agent lets the writer agent merge exactly that head. **Amended (slice 5, owner
     2026-11-03):** the approval is a GitHub review plus an `agent-review` commit status on `head_sha`, both posted by
     the provisioner (`PostReview`), not a core record: core keeps nothing about it. The reviewer's `submit_review`
     reaches core's `SubmitReview`, which checks the grant, the thread and that the repo is the one the reviewer's
     credentials name, and holds no GitHub credential. The provisioner refuses a closed PR and a head that moved past
     the reviewed SHA.
   - The review is `APPROVE` or `REQUEST_CHANGES` only on a same-repo PR the owner opened; on the bot's own PR
     (GitHub refuses self-approval), a fork's or a stranger's it is posted as `COMMENT`. Its body starts with the
     verdict either way. On an owned PR (the owner's or the bot's, same repo) the status is `success` for approve and
     `failure` for changes, so a fleet-written PR gets its merge right from the status; a comment posts none. A fork's
     or a stranger's PR gets no status at all: its code ran in the reviewer (tests run anyway, owner 2026-11-03), so
     its verdict is text, never a green check. A fork's or a stranger's PR still merges only through an
     owner card (below). Each repo's ruleset
     requires `agent-review` on the default branch (not yet set). A push after approval voids it: the status is on the
     old SHA.
   - The reviewer runs read-only (`git.mode: none`), and a writer learns the verdict through a hand-off that
     @mentions it.
   - A stranger's PR merges only through an owner card.
   - So the default branch holds only content written and approved by fleet agents, or chosen by the owner.
10. **Closing** (kept from ADR-0079): a human close closes the threads; a fleet merge into the default branch closes
    them; any other fleet close becomes a "Close threads" card. Capacity is unchanged: a writer and a reviewer need
    two sessions at once, and `MAX_EXTERNAL_SESSIONS=1` (ADR-0078 §7) makes the second a card until a deploy raises it.
11. **Dropped from ADR-0079:** the provenance ledger, `ForgeWrite` as a trust mechanism, echo matching and the intent
    wait.
    - **Kept, narrowed (owner, 2026-10-29):** a GitHub write path through the provisioner, which holds the App key,
      for exactly two callers: running a chosen card's bound effect, and `PostReview` (slice 5), which posts an agent's
      GitHub review and its `agent-review` commit status. The provisioner mints a token per repository with only the
      permission that write needs (a review: pull requests and statuses write, metadata read). Core still holds no
      GitHub credential, and the path records nothing about trust.
12. **Bridge side** (a dependency on `ukubi-bridge`; not changed here; amends bridge ADR-0060 §6):
    - deliver `pull_request.labeled`, `issues.opened` and `issues.labeled`;
    - send `actor_trusted` (the addresser is T0) separately from `thread_owned` (an owned, same-repo subject), in place
      of today's single `trusted = Trusted[actor] && owns(author)`.

## Alternatives considered

- **Taint with read-only enforcement** (this ADR's first draft; slice 1 built and reviewed as #341, closed unmerged).
  Rejected by the owner, 2026-10-29: it caged ordinary work (checking one's own CI tainted a session for good) to
  guard a path the address-only wake already closes for strangers.
- **Taint as a hand-off bit only** (a session holding a stranger's text cannot wake others). Rejected by the owner,
  2026-10-29: hand-offs between our own sessions stay free, and the wake gate is the boundary.
- **Trust the bot's events.** Its own pushes and comments would wake loops on the fleet's own writes; an explicit
  address is enough.
- **ADR-0079 as written.** Heavy (a ledger, four tools, a write path, an echo wait), and automatic by default.
- **Wake by humans only.** Kills agent hand-offs.
- **One GitHub App per definition.** Hand-made Apps, and still per definition, not per session.
- **The owner's click makes agent prose T0.** That launders through the click.
- **A slim ledger.** Once bot events never wake, trust does not need one.

## Consequences

- Strangers' words never start work, but they can steer a session the owner or the fleet started, and that session
  can hand off. The owner accepts this (2026-10-29); bound card effects and the merge right are the checks left.
- A rubber-stamped option still carries only its bound effect.
- Card volume must be measured before this is called done.
- Code that changes: `dispatch.gate`, `route` and `Render`; core's taint (`Open`'s `Untrusted`,
  `sessions.Store.Tainted`, `Publish`'s trust bit, the island's tainted-thread path); `Principal.Admin()` and
  `frame-ancestors`; the proposals store (a card kind) and the console's decision UI (ADR-0043's dock shows cards).
- Core has no GitHub write path (ADR-0078 §5) and holds no GitHub credential (ADR-0075). Card effects and the
  `agent-review` status go through the provisioner, which holds the App key.

## Rollout

Slice 1 is built. Slices, in order:

1. The address-only gate, and dropping the bot's events and unaddressed GitHub events on subjects with no open thread.
2. The `Decision` interface and store, the API, `draft_card`, non-blocking permission and plan decisions with
   one-time grants, `DECISION_WAIT`, and the console UI.
3. Removing core's taint.
4. The bridge's events and trust facts.
5. The merge right: the `agent-review` status and the rulesets.
6. Admin surfaces (the game) and core's confirm page; islands stay read-only, `frame-ancestors 'none'` everywhere.
7. Folding the old decision kinds into cards.

## Amendment 2026-12-03: entity calls join the surface list

**Status: Proposed** (the owner accepts). Context: the fleet channel,
[plans/2026-11-29-fleet-channel.md](https://git.bnei.dev/MohammadBnei/ukubi-docs/src/branch/main/plans/2026-11-29-fleet-channel.md)
(MVP step 0), and mountain `plan/30` (mountain #151, the strategy command layer). This amends §7 (the surface's call
list). The confirm-first rule, the reversible-yes-only rule and the origin rules stand for cards, with one widening:
§7 refuses an answer in the owner's own words from a surface, but `PostToEntity` posts the owner's own words,
unconfirmed, into any attached `BC` session. This is an accepted risk (the owner accepts with this amendment), a
widening of [ADR-0084](0084-long-lived-agents.md) A8 from characters to every attached session.

- The surface list in `core/internal/agentsvc/authz.go` (`surfaceCalls`) gains five owner-only `AgentService` calls:
  `ListEntities`, `ReadEntityThread{subject, since_seq}`, `PostToEntity{subject, text, reply_to_seq}`, `WatchEntity`
  and `ForkEntity{subject}`. The exact wording of the list is in [ADR-0084](0084-long-lived-agents.md) amendment A10;
  this section is the card-side statement that §7's "list, get, watch, answer" now also covers them, and only them.
- Each is a table row `{member: true}` with `client` false, and each handler starts with `ownerOnly(ctx)`
  (`core/internal/agentsvc/characters.go`), exactly as the character API does. A registered client (9091) and an island
  origin are refused on every one.
- `ForkEntity` never acts. It drafts a card whose single bound effect is `open_session` (T0, `BC`, `default` permission
  mode, supervised, [ADR-0086](0086-rule-of-two.md) §4) and returns the URL of
  core's confirm page (`/decisions/confirm`), so the start itself goes through the existing confirm path (one tap and
  a sign-in under 10 minutes old, §7). The brief is prefilled from the thread with outside text fenced; the fence is advisory, the card effect is the control.
- Cards stay the record of anything the owner must decide. An entity thread is a window, not a second inbox.

## Amendment 2026-12-08: a surface answers every option in place

**Status: Accepted** (owner, 2026-12-08: "treat sign-in security from authentik, not from the fleet"). This amends §7.
An admin on an admin surface (an origin in `FLEET_ADMIN_ORIGINS`, e.g. `https://game.bnei.dev`) now answers EVERY
option in place: a permission's Allow (once or remembered by option), a plan's Approve, any card option including
the core verbs (`catalogue` actions, `open_pr`, `open_session`), and free `own_text`. `AnswerDecision` no longer
returns `agent.decision_confirm_required`, and `confirmFirst` (with `Principal.fleet`) is deleted. What stays: a
surface answers a question, permission or plan only by a card option id (no raw behavior, scope, mode or withdraw);
`surfaceCalls` is unchanged; islands (non-admin origins) are not surfaces and stay member-only and read-only; core's
confirm page (`/decisions/confirm`) still serves the console's links and `ForkEntity`'s start card (ADR-0084).

**Accepted risk:** a script running in the game page, under the owner's authentik session, can with no further
sign-in approve tool runs (Bash and the rest) and plans, run catalogue actions (cluster restarts and the like), open
PRs, start `BC` sessions, and answer cards in the owner's own words. The boundary is the authentik sign-in, the exact
admin-origin list, and the page's CSP.

## Amendment 2026-12-12: the roster and resident threads join the surface list

**Status: Accepted** (owner ruling 2026-12-12, "Amend both"; W5's live runs built as `WatchRuns`, see "Built" at the
end of this amendment; the rest not built). Context: ukubi-docs
`plans/2026-12-09-fleet-first-class.md`, W5 and W6. This amends §7 (the surface's call list) and
[ADR-0067](0067-shared-and-private-sessions.md) §2's read rule for one case.

**Decision.**

1. **W5, the roster.** Two new owner-only `AgentService` calls join `surfaceCalls`
   (`core/internal/agentsvc/authz.go`): `ListAgents` and `WatchAgents`. The names are proposed here and may change
   in the PR that builds them.
   - A row is whole and replaces the previous row with the same key. It carries kind, definition, repo, home,
     `parent_id`, presence (`idle`, `working{step, label, since}` or `waiting_on_you`), stuck, `finished_at` and the
     ids of its open decisions.
   - Core derives presence and attention once. The console's `bucketSessions` (`dashboard/src/sessionState.ts`),
     the game's `CHARACTER_STATES` and its `residents.go` become projections of the row. Their own bucketing is
     deleted later, in their own PRs.
   - When the game reads the roster, it stops using `WatchCharacters`, its separate `WatchDecisions` stream and the
     resident live frame. The roster replaces them; it is not a fourth stream.
2. **W6, the game client's threads.** Three new owner-only calls join `surfaceCalls`: `ReadAgentThread`,
   `WatchAgentThread` and `PostToAgentThread`, addressed by `{repo, key}` (`sessions.thread_key`). Names are
   proposed, as above.
   - New rule: an admin member on an admin origin may read, watch and post on a thread owned by
     `client:ukubi-game`. No other client's thread opens this way.
   - The `game-*` building residents are retired (ADR-0091 ruling). The game client's threads are what remains: its
     foreman and worker threads, and future talk threads.
   - Owner talk with residents moves from browser → game server → core to browser → core. The game's
     `/api/resident/say` and its `said` frame are deleted later.
   - The foreman's turns are written to a core thread. `Invoke` from the foreman sets `parent_id` on the run it
     starts. The foreman gets a roster row only after its turns live in core.

**Why.** Today three clients bucket the same sessions three ways and drift. One derivation in core ends that.
The owner's talk with the game's agents lives in the game server today, so the console cannot replay it.

**Why browser → core, never a relay.** The game server's bearer is the `ukubi-game` client. It serves guests, and
[ADR-0091](0091-roles-and-a-repo-per-session.md) (Proposed, PR #524) narrows what it may do. Owner data must not
flow through it. The owner's page calls core directly with the owner's
authentik cookie, as every surface call already does. This does not conflict with ADR-0091. This amendment gives the
game client nothing new.

**Trust boundary.**
- Each new call is a table row `{member: true}`, `client` false, and each handler starts with `ownerOnly(ctx)`
  (`core/internal/agentsvc/characters.go`, i.e. `Principal.AnswersCards()`): an admin in the console or on an
  origin in `FLEET_ADMIN_ORIGINS`.
- Refused: a guest (no fleet cookie, or a member who is not in `platform-admins`); a visitor from an island origin,
  admin or not (`Principal.Origin` set, `Surface` false); the game server's bearer on 9091; any other origin, which
  `auth.CORS` (`core/internal/auth/cors.go`) and `MemberInterceptor` already refuse.
- The read rule is a new branch next to `canSee` and `canAnswer` (`core/internal/agentsvc/threads.go`). `canSee`
  refuses a surface, because `Admin()` requires `Origin == ""`. Only the character thread calls (ADR-0084 A5,
  `lifecycle.go`) read client-owned rows today, and only standing ones. The branch checks `AnswersCards()` plus the
  owning client, never a name prefix, and nothing else changes in `canSee`.
- Tests that must exist before merge: each new call refused for a non-admin member on the admin origin, for an
  admin on an island origin, and for a client principal; a surface read refused for another client's thread and
  for a standing row; `TestAuthzTable_CoversEveryMethod` passing with the new rows.

**Consequences.**
- `parent_id` does not exist in the proto or the sessions store today. W5's row and W6's `Invoke` add it.
- `ListCharacters` and `WatchCharacters` overlap with the roster. They stay until the game has moved, then go.
- The character thread calls, the entity calls (2026-12-03) and these calls should end as one set. The build PR
  extends one set and does not add a third.
- A script in the game page, under the owner's session, can read and post to the game client's threads. This is
  the same accepted risk as ADR-0084 A8 and Amendment 2026-12-08, widened to the game client's threads.

**What this does NOT do.**
- No CORS on DashboardService for the game origin. It exposes pod and lease internals that AgentService hides.
- No `Open` from a surface. `Open` stays client-only; a surface reads and posts on threads the client opened.
- No roster or thread access for guests, islands or the game server.
- No change to how cards are answered.

**Built: W5's live runs, `WatchRuns` (2026-12-23).** One call, not two: a watch's first frame is the list.
- A row is a session that holds a pod, waits for one, or is parked: id, repo, role, model, title, state
  (`GetStatus`'s), since when, whose move it is, the last tool call, and the time of the last event. Core derives all
  of it on each read (`sessions.LiveRuns`); there is no new column and no cache.
- The last call is a kind (`toolKinds`, `core/internal/agentsvc/runs.go`) and a result. The name, the input and the
  output of the tool stay in the database.
- Core sends no `stuck`: it sends the time of the last event, and the reader decides what is stale.
- Not in the row yet: `parent_id` (no column exists), `home`, `finished_at` (a run that ended leaves the set) and the
  ids of open decisions (`WatchDecisions` names them). So the game keeps `WatchCharacters` and `WatchDecisions`.
- Extending `WatchCharacters` was refused: its key is a character's name and its rows exist without a session.

