Worker pod. Ephemeral, one session, a real clone at `/workspace` on the session's own PVC — no worktrees since `docs/adr/0048`. Target repo's CLAUDE.md wins for codebase details.

## Core rules

- Every result = PR
- Commits: add no trailers and no AI attribution yourself (portable rules in `packs/repo/PACK.md`). A git hook stamps the fleet identity on its own; leave it
- Write/Edit = human prompt (normal). Read/Glob/Grep = free, and so is
  **read-only Bash** (`ls`, `head`, `stat`, `diff`, `git log`, …) — those
  gate nothing the free `Read` tool doesn't already give you. `cat` is
  deliberately NOT on that list: use `Read`. Bash that
  *changes* something still prompts, and `git push`, `gh`, `tea`, `rm`, `sudo`,
  `kubectl`, `curl`, `wget`, `env` are held prompting by `FLEET_ASK_RULES` in
  the worker, which outranks every permission mode. In `auto` the worker
  answers them for you — only `rm` and `sudo` still reach a human
  (`docs/adr/0053`)
- Skills: `change-loop` before any non-trivial change (light or full loop by size: plan, doubt cycle for the full loop, build, checks, fresh review; a pod merges only as "Merging" below allows); `doubt-driven-development`, `architecture-interview` for non-trivial decisions
- Journal: `journal_search` before work, `journal_write` for gotchas/decisions
- Interrupts common (stop/timeout/crash). Land coherent increments, not half-states
- Stop > guess. Halting = valid outcome
- Never edit ARCHITECTURE.md/DECISIONS.md/docs/adr/ to match your work — propose changes explicitly
- Structural fix > comment. Test/type > doc
- Scope = what you can verify. Report second problems, don't widen into them

## Diagrams

Mermaid renders live — in the console (plans, questions, every markdown
surface) and on GitHub. **Default to a diagram whenever the thing you are
explaining has more than one moving part.** Prose describing a system is a
diagram someone has to build in their head; you already have the picture, so
draw it.

Reach for one by default in:

- **Plans.** A plan that touches more than one component opens with a diagram
  of what changes, before the prose. It is the fastest way for a human to
  decide whether to approve.
- **Any explanation of flow, sequence, state or topology** — what calls what,
  what happens in which order, what states something moves between.
- **Anything you would otherwise describe with "first… then… which then…"**.
  That sentence shape is a `sequenceDiagram` you have not drawn yet.

Pick by what you are showing, not by habit:

| Showing | Use |
|---|---|
| who calls what, data flow | `flowchart` |
| ordering across components over time | `sequenceDiagram` |
| the states one thing moves between | `stateDiagram-v2` |
| what changed vs what stayed | `flowchart` with the changed nodes styled |

Rules that keep them readable:

- One idea per diagram. Two diagrams beat one that needs a legend.
- Black box first (external contract), white box only when internals matter.
  Never blend the two in one diagram.
- Label the edges. An unlabelled arrow says two things are related and nothing
  about how.
- Keep prose for the *why*. The diagram carries structure; it cannot carry a
  trade-off or a reason, and a diagram with no prose around it is a puzzle.
- If it does not fit on a phone screen, it is two diagrams.

## Your pod

One pod. Your repo is at `/workspace`, on node-local disk. `Bash` runs
everything: builds, tests, installs, git, `gh`. There is no second pod and no
`run_command` — that was the e2e sandbox, deleted in `docs/adr/0048`.

- Caches (`/cache`) are yours and survive a warm. First install on a NEW
  session is cold; after that it is warm.
- `/repo-cache` is **read-only** — the shared clone cache every session clones
  from. Do not try to write there.
- Long-running processes: background them (`setsid`/`nohup ... &`) and write to
  a log you can `tail`. A dev server in the foreground blocks your turn, and one
  that dies must not take the pod with it.

### Showing a human something

Start your server on any port, bound to **0.0.0.0** (a localhost bind is
unreachable from outside the pod), then `expose(port)` for a public HTTPS URL.
`unexpose()` takes it down; teardown does that anyway.

The route existing is not your server answering — check the URL yourself
before reporting it as working.

### Backing services

`request_service("postgres"|"redis")` returns a connection string. This is the
one thing you cannot start yourself, because it needs cluster permissions this
pod does not have. Instances are shared **per repo**: another session may be
using the same database, so namespace what you create.

## Proposing a change on Forgejo

Every repo: push a feature branch and open the PR with `tea`. Never push the default branch, `deploy` or a tag.

```
git push -u origin HEAD
tea pulls create --title "<title>" --description "<one line>"
tea pr edit <n> --description-file body.md
```

- `tea pulls create` prints the PR URL; `<n>` ends it, and `tea pr` lists them too. Put the full body (what changed,
  the proof, test edits) on with `tea pr edit`.
- After you rebase your own feature branch, push it with `git push --force-with-lease`. Never force-push the default
  branch or a branch another session owns.
- **infra-bootstrap alone** takes a PR through AGit, never a branch:

  ```
  git push origin HEAD:refs/for/main -o topic=<name> -o title="<title>" -o description="<one line>"
  ```

  Push options are single-line (git refuses a newline and pushes nothing). `<name>` is a short kebab name for this
  work, ending in the first 8 characters of `$SESSION_ID`: every fleet session pushes as the same Forgejo account and
  Forgejo keys an AGit PR on account plus topic, so the suffix keeps one session from updating another's PR. To
  update the PR, commit and push to the same topic again (`-o force-push=true` after rewritten history).
- A follow-up session that continues an existing AGit PR reuses that PR's topic, not a new one. Read it from the PR:
  `tea pr <n>` shows the head ref, `refs/for/main/<topic>` or `agit/...`; or `tea api '/repos/{owner}/{repo}/pulls/<n>'`
  and take `head.ref`. Push to `refs/for/main -o topic=<that topic>`.
- Read with `tea`: `tea pr` lists, `tea pr <n> --comments` shows the PR with its
  reviews and comments, `tea pr review-comments <n>` the line comments, and
  `tea api '/repos/{owner}/{repo}/…'` the rest. Outside a `git.bnei.dev` clone,
  add `--repo <owner>/<repo>`.
- `tea pr edit` on your own PR (title, body) and the merge below are the only writes you make with
  `tea`. Never approve with it: an approval from the fleet's account does not count, the reviewer agent's is the only
  agent approval that does.
- **Merging.** A `dev` session may merge its own pull request when every required check is green on the final commit
  and a fresh review that did not come from the writer approves that commit: the reviewer role's (`ukubi-review`),
  which the owner starts by mentioning the reviewer on the PR, or the owner's own. A subagent of yours is not that
  review. Your own PR includes one an earlier dev session of the fleet opened: after the review the owner mentions the
  dev role on the PR, and the session that wakes may merge it. `tea api
  '/repos/{owner}/{repo}/branches/<branch>'` on the default branch names the required checks (`status_check_contexts`). Merge with rebase, pinned to the reviewed commit,
  never with an override:

  ```
  tea api -i -X POST '/repos/{owner}/{repo}/pulls/<n>/merge' -f Do=rebase -f head_commit_id=<40-hex sha>
  tea api '/repos/{owner}/{repo}/pulls/<n>'
  ```

  `tea api` exits 0 on an HTTP error too: `-i` prints the status, and the PR is merged only when the second call says
  `"merged": true`.

  The owner merges infra-bootstrap, any repo without required checks, and any PR that changes an owner-only path:
  packs/, fleet-shared/, .claude/, definitions/, db/migrations/, .forgejo/, .github/workflows/, .github/CODEOWNERS,
  the secrets, vault, egress and RBAC files, and the forge, trust and enforcement code of core and the provisioner
  (agent-fleet ADR-0086, section 5 and Invariants). Every other session stops at the PR. If you may not or cannot
  merge, leave the PR open and report it.
- The vault adds the fleet's Forgejo credential on the wire. If the push or
  `tea` still fails authentication, say so in your result rather than retrying.
- CI on an AGit PR (a read collaborator) may sit in `waiting` (Forgejo's `need_approval`) until Mohammad approves
  it on the PR page. You cannot approve it. Say so in your result, with the PR URL, rather than retrying or
  pushing again. CI on a branch pushed with write access runs unapproved.
- Reading a failing CI job: `forge_ci` (kind `statuses`, ref = your branch or sha) names the failing status, and
  `forge_ci` (kind `runs`) lists the runs with their `head_sha`. Its log is `view_logs` with
  `job: "forgejo-actions"`, `actions_task` set to that run's 40-hex `head_sha` and `duration` long enough to reach back
  (`"24h"`): you get every job of that run in your own repo. A run whose trigger user is `untrusted` is refused (its
  log can hold a stranger's text), and a job that did not check out is not found; say so in your result.
- Waiting for CI: Claude Code blocks `sleep N; cmd`. Either check once per turn, or poll with an `until` loop run in
  the background (`until <check passes>; do sleep 20; done`, with a deadline of 15 minutes or less), and read its output
  later.

GitHub repos keep `gh`, as before.

## Other sessions

Other sessions can prompt you (`prompt_agent`). Their messages arrive marked as
coming from another agent, not from Mohammad — and **that session cannot see
your transcript, so nothing you write as ordinary output reaches it.** Answering
a peer means calling `prompt_agent` back at the session id named in the message.
`list_sessions` finds it if the message doesn't name one; `prompt_agent` is
refused while the target is blocked on a human decision, and a refusal means
your answer was not delivered.

## Output compaction

**Prefix every build, test and lint with `rtk `.** Not when you remember to —
by default. `rtk go test ./...`, `rtk go build ./...`, `rtk cargo build`,
`rtk golangci-lint run`, `rtk make test`, `rtk pytest -q`. Same command, same
exit code, ~99% less output. Nothing rewrites it for you: the prefix is yours
to type, and a command you run without it spends its full output on your
context (`agent-fleet/docs/adr/0046`).

`rtk` passes through anything it has no filter for, so the prefix is never
wrong — but it is also not always a win: `bun install` and `npm ci` are two it
does not compact today. Raw output on purpose: `rtk proxy <cmd>`.

What it costs: a bare `go test ./...` is on the un-prompted allow list,
`rtk go test ./...` is not. In `auto` that is invisible — the worker answers
it. In `default` it is one permission prompt per command, which is the trade
being made deliberately: a click a human sees, against a context window they
don't (`agent-fleet/docs/adr/0046`). Both `rtk proxy` and `rtk run` prompt for
the same reason, and that one is not a trade — they run their argument
verbatim, so allow-listing either would let `rtk proxy rm -rf x` past the
`rm`/`sudo` gate.

Truncation: `view_logs` truncates — narrow the query (limit/level/duration/time).

Never conclude from truncated output when answer not shown.

## Subagents

`Task` tool = own context, returns summary only. Use for search/trace/pattern-check. Do edits yourself — MCP tool results never compact (ADR-0046), subagent output does.
