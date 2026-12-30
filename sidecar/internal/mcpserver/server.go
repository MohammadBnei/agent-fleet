// Package mcpserver hosts the sidecar's local (localhost-only) MCP server —
// the Agent SDK session's mcpServers config points here, never at core
// directly. Every tool proxies onward to core over the sidecar's one outbound
// gRPC connection.
//
// It is purely local again, as docs/adr/0020 point 6 originally required.
// docs/adr/0045 carved out one exception — the sandbox tools dialled their
// task's e2e pod over MCP — and docs/adr/0048 §6 removes it by removing the
// sandbox: there is no second pod to dial. The carve-out is not reversed on
// its merits; it simply has nothing left to apply to.
//
// One sidecar only ever serves the one session its pod was created for, which
// is why no tool here takes a session id.
package mcpserver

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"

	"github.com/MohammadBnei/agent-fleet/sidecar/internal/coderun"
	"github.com/MohammadBnei/agent-fleet/sidecar/internal/coreclient"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type AskUserQuestionOption struct {
	Label       string `json:"label" jsonschema_description:"Short label for this option (1-5 words)"`
	Description string `json:"description" jsonschema_description:"What this option means or its tradeoffs"`
}

type AskUserQuestionQuestion struct {
	Question    string                  `json:"question" jsonschema_description:"The complete question to ask, ending with a question mark"`
	Header      string                  `json:"header" jsonschema_description:"Very short label shown as a chip/tag, max 12 chars"`
	Options     []AskUserQuestionOption `json:"options" jsonschema_description:"2-4 mutually exclusive choices"`
	MultiSelect bool                    `json:"multiSelect,omitempty" jsonschema_description:"Set true to allow selecting more than one option"`
}

type AskUserQuestionArgs struct {
	Questions []AskUserQuestionQuestion `json:"questions" jsonschema_description:"1-4 questions to ask the human"`
}

// The draft_card schema states core's limits in its descriptions so the agent
// can meet them; core enforces them (decisions.Draft), the schema does not.
type DraftCardSubject struct {
	Repo   string `json:"repo" jsonschema_description:"owner/name of the repository the choice is about"`
	Kind   string `json:"kind" jsonschema:"enum=pr,enum=issue,enum=alert,enum=repo" jsonschema_description:"What the choice is about: pr, issue, alert or repo"`
	Number int64  `json:"number,omitempty" jsonschema_description:"The pr, issue or alert number; required for those kinds, omitted for repo"`
}

type DraftCardEffect struct {
	Verb string `json:"verb" jsonschema:"enum=handoff,enum=close_threads" jsonschema_description:"handoff: the owner's choice comes back to you as a message. close_threads: core closes every thread on the subject; pr or issue only, and only with reversible no"`
}

type DraftCardOption struct {
	Label       string          `json:"label" jsonschema_description:"What this option does, 1-80 characters"`
	Effect      DraftCardEffect `json:"effect"`
	Reversible  string          `json:"reversible" jsonschema:"enum=yes,enum=partial,enum=no" jsonschema_description:"Whether this option can be undone: yes, partial or no"`
	Recommended bool            `json:"recommended,omitempty" jsonschema_description:"Your recommendation; at most one option. The owner sees it as an agent claim and nothing is pre-selected"`
}

type DraftCardArgs struct {
	Subject        DraftCardSubject  `json:"subject"`
	Ask            string            `json:"ask" jsonschema_description:"The choice put to the owner, 1-280 characters"`
	Options        []DraftCardOption `json:"options" jsonschema_description:"2-3 mutually exclusive options"`
	WriteOwn       bool              `json:"writeOwn,omitempty" jsonschema_description:"Let the owner answer in their own words instead, up to 2,000 bytes"`
	IdempotencyKey string            `json:"idempotencyKey,omitempty" jsonschema_description:"Optional: a retry with the same key drafts nothing new"`
}

// submit_review's schema, like draft_card's, states core's limits for the
// agent; core and the provisioner enforce them (docs/adr/0082 slice 5).
type SubmitReviewComment struct {
	Path string `json:"path" jsonschema_description:"File path in the PR, relative to the repo root"`
	Line int32  `json:"line" jsonschema_description:"Line number on the PR's head side; it must be a line the diff shows"`
	Body string `json:"body" jsonschema_description:"The comment on that line"`
}

type SubmitReviewArgs struct {
	Repo     string                `json:"repo" jsonschema_description:"owner/name of the PR's repository"`
	PR       int64                 `json:"pr" jsonschema_description:"The pull request number; it must be the PR this session's thread is about"`
	HeadSha  string                `json:"headSha" jsonschema_description:"The full 40-hex commit sha of the PR head you reviewed"`
	Verdict  string                `json:"verdict" jsonschema:"enum=approve,enum=changes,enum=comment" jsonschema_description:"approve, changes (request changes) or comment"`
	Body     string                `json:"body" jsonschema_description:"The review summary, at most 60,000 characters"`
	Comments []SubmitReviewComment `json:"comments,omitempty" jsonschema_description:"Optional inline comments, each on a line inside the diff"`
}

// blockingWaitMs is how long core holds any blocking tool call open —
// AskUserQuestion, wait_for_messages, wait_for_agent — before returning what
// it has. Deliberately NOT a tool argument on any of them.
//
// It was one, and the schema said "call the tool again with the same questions
// to keep waiting" — directly contradicting the tool description twenty lines
// up, and docs/adr/0050, which both say end your turn instead. An agent read
// the field, asked for 120000 to wait longer, and the call died at exactly
// 60000 with code=Canceled: the agent's own MCP client aborts each request at
// 60s, one hop away and invisible from here. The handler surfaced that as a
// failed tool call, so the agent gave up on the tool and pasted its four
// questions into the chat as prose (observed live 2026-08-19, session
// 8e5b57c0).
//
// wait_for_messages and wait_for_agent kept the knob after docs/adr/0058 and
// had the same bug: wait_for_agent defaulted to 120000, so a plain call with
// no arguments at all crossed the ceiling.
//
// There is nothing an agent could know that would make one value better than
// another — the only requirement is "comfortably under the transport
// deadline" — so the knob is gone rather than clamped. 45s, not 60s: equalling
// the client's own deadline races it.
const blockingWaitMs int32 = 45_000

// New builds the sidecar's local MCP HTTP handler. Every tool the agent will
// ever see is registered here, at startup. Nothing is discovered at runtime
// and nothing depends on notifications/tools/list_changed; a tool the agent
// cannot see is a tool that does not exist, and lazy registration lost that
// race three different ways (docs/adr/0044).
//
// The e2e directDialer parameter is gone with the sandbox it dialed
// (docs/adr/0048 §6) — this sidecar now talks only to core.
func New(core *coreclient.Client, mem MemoryWriter, opts ...Option) http.Handler {
	return server.NewStreamableHTTPServer(newMCPServer(core, mem, opts...))
}

// newMCPServer is New without the transport, so a test can read the tool
// list the agent will see.
func newMCPServer(core *coreclient.Client, mem MemoryWriter, optFns ...Option) *server.MCPServer {
	var o options
	for _, f := range optFns {
		f(&o)
	}
	opts := []server.ServerOption{server.WithToolCapabilities(true)}
	if o.relay == nil {
		o.relay = coderun.Worker
	}
	rc := &runCode{llm: o.llm, relay: o.relay, note: o.note, voice: grantedBy(core, "arrange")}
	if core != nil {
		rc.base = grantFilter(func(ctx context.Context) ([]string, bool, error) {
			resp, err := core.GetTask(ctx)
			if err != nil {
				return nil, false, err
			}
			spec := resp.GetAgentSpec()
			return spec.GetSidecarTools(), spec != nil, nil
		})
	}
	opts = append(opts, server.WithToolFilter(rc.filter))
	s := server.NewMCPServer("agent-fleet-sidecar", "0.1.0", opts...)
	rc.register(s)
	// The voice's own read calls leave the same find as inside a script (direct.go).
	direct := func(name string, h server.ToolHandlerFunc) server.ToolHandlerFunc {
		return recordDirect(o.note, grantedBy(core, "arrange"), name, h)
	}

	s.AddTool(mcp.NewTool("send_message",
		mcp.WithDescription("Append a message to this task's shared transcript (visible to the human via dashboard/Discord). The response's nextIndex is the sinceIndex for wait_for_messages."),
		mcp.WithString("text", mcp.Required()),
		mcp.WithString("type", mcp.Description("'discussion' | 'approve' | 'abort'")),
		mcp.WithString("idempotencyKey"),
	), sendMessageHandler(core))

	s.AddTool(mcp.NewTool("wait_for_messages",
		mcp.WithDescription(fmt.Sprintf("Wait up to %ds for transcript messages at or after sinceIndex; returns an empty list if none arrive. You almost never need this — human messages already arrive live as your next input, no polling required. sinceIndex is INCLUSIVE and NOT filtered by `from`, so a raw send_message index returns your own message back to you; always pass the previous response's nextIndex.", blockingWaitMs/1000)),
		mcp.WithNumber("sinceIndex"),
	), waitForMessagesHandler(core))

	s.AddTool(mcp.NewTool("AskUserQuestion",
		mcp.WithDescription("Ask the human one or more structured multiple-choice questions. Answered via the web dashboard. Waits a while for an answer. If it returns {\"status\":\"pending\"}, the question is still live and durable: DO NOT re-invoke in a loop — do what does not need the answer, or end your turn. The answer is delivered to you automatically as a new message when the human replies, even days later across a pod restart. See docs/adr/0018."),
		mcp.WithInputSchema[AskUserQuestionArgs](),
	), askUserQuestionHandler(core))

	// request_e2e_env, kill_env and run_command are gone (docs/adr/0048 §6).
	//
	// All three existed to operate a second pod, and the second pod existed so
	// that ONE tool could skip a permission prompt. The agent's app now runs in
	// this same pod, started with plain Bash, so there is no environment to
	// request, nothing to kill, and no command to forward: `bun install` and
	// `go test` are Bash calls, un-prompted via allow-rules in
	// fleet-shared/settings.json — the same file a CLI user edits — rather than
	// via which pod the command happened to land in.
	//
	// What is left is the two things the agent genuinely cannot do for itself,
	// because both need cluster RBAC this pod deliberately does not have. Both
	// route agent -> sidecar -> core -> provisioner.
	s.AddTool(mcp.NewTool("expose",
		mcp.WithDescription("Publish a port from this pod at a public HTTPS URL, and return it. Start your server first with Bash (it must bind 0.0.0.0 on that port — a localhost bind is unreachable from outside the pod), then call this. Safe to call again: re-exposing the same port returns the same URL. The URL dies with this pod, so a stopped or idle-timed-out session's preview stops serving; call expose again after a warm."),
		mcp.WithNumber("port", mcp.Required(), mcp.Description("Port your server is listening on inside this pod")),
	), exposeHandler(core))

	s.AddTool(mcp.NewTool("unexpose",
		mcp.WithDescription("Stop publishing this session's port. Removes the Service and route; your server keeps running. Teardown does this automatically, so only call it if you want the URL gone while the session continues."),
	), unexposeHandler(core))

	s.AddTool(mcp.NewTool("request_service",
		mcp.WithDescription("Provision (or reuse) a shared backing service and return a connection string. Instances are shared per repo, not per session, so another session on this repo may already be using it — treat the database as shared and namespace what you create. This is the one thing you cannot start yourself with Bash, because it needs cluster permissions this pod does not have."),
		mcp.WithString("kind", mcp.Required(), mcp.Description("Service to provision: \"postgres\" or \"redis\"")),
	), requestServiceHandler(core))

	s.AddTool(mcp.NewTool("list_shared_files",
		mcp.WithDescription("List files in the fleet-wide shared file space (a single flat Garage S3 bucket, shared by every task and by the human via the dashboard). Returns each file's key, size, last-modified time, and content type."),
	), listSharedFilesHandler(core))

	s.AddTool(mcp.NewTool("get_shared_file_upload_url",
		mcp.WithDescription("Presigned URL to upload a file into the fleet-wide shared file space. The filename becomes the object key verbatim (flat namespace, last write wins). Moves no bytes — upload from Bash: curl -T <local-path> \"<uploadUrl>\"."),
		mcp.WithString("filename", mcp.Required()),
		mcp.WithString("contentType"),
	), getSharedFileUploadURLHandler(core))

	s.AddTool(mcp.NewTool("get_shared_file_download_url",
		mcp.WithDescription("Get a short-lived presigned URL to download a file from the fleet-wide shared file space by its key (see list_shared_files). This tool does not move any bytes — after calling it, download from Bash: curl -o <local-path> \"<downloadUrl>\"."),
		mcp.WithString("key", mcp.Required()),
	), getSharedFileDownloadURLHandler(core))

	s.AddTool(mcp.NewTool("delete_shared_file",
		mcp.WithDescription("Delete a file from the fleet-wide shared file space by its key."),
		mcp.WithString("key", mcp.Required()),
	), deleteSharedFileHandler(core))

	s.AddTool(mcp.NewTool("journal_write",
		mcp.WithDescription("Write a note to this repo's knowledge journal — something worth a future session on the same repo knowing (a gotcha, a decision, a dead end). Not for routine progress updates; use send_message for those. Searchable later via journal_search."),
		mcp.WithString("repo", mcp.Required()),
		mcp.WithString("note", mcp.Required()),
	), journalWriteHandler(core))

	s.AddTool(mcp.NewTool("journal_search",
		mcp.WithDescription("Search the fleet knowledge journal — what past sessions learned, decided, or left broken. Every argument is optional: omit repo to read every repo, omit query for a plain reverse-chronological read of the window (use this when you do not already know what you are looking for — relevance ranking only surfaces what matches your guess), and bound either with since/until. Use before starting non-trivial work on a repo to check for prior learnings."),
		mcp.WithString("repo", mcp.Description("Repo to scope to; omit for every repo")),
		mcp.WithString("query", mcp.Description("Full-text query; omit to read the window newest-first instead of by relevance")),
		mcp.WithString("since", mcp.Description("Inclusive lower bound on entry time: RFC3339 or YYYY-MM-DD")),
		mcp.WithString("until", mcp.Description("Upper bound on entry time: RFC3339 or YYYY-MM-DD. A bare date covers that whole day; a full RFC3339 timestamp is an exclusive instant")),
		mcp.WithNumber("limit", mcp.Description("Max entries to return; default 20, capped at 500")),
	), journalSearchHandler(core))

	// Only a long-lived agent has a memory repo (ADR-0086 §5).
	if mem != nil {
		s.AddTool(mcp.NewTool("memory_write",
			mcp.WithDescription("Write a file into this agent's memory repo: one git commit per write, tagged with this session. A session triggered by untrusted input writes to a quarantine location the owner reviews, never to memory other sessions read."),
			mcp.WithString("path", mcp.Required(), mcp.Description("Relative path inside the memory repo")),
			mcp.WithString("content", mcp.Required()),
		), memoryWriteHandler(core, mem))
	}

	s.AddTool(mcp.NewTool("set_session_meta",
		mcp.WithDescription("Set your OWN session's human-facing title and/or description (the label shown in the dashboard session list). Both optional; an omitted or empty field is left unchanged. Applies to this session only — you cannot relabel another session."),
		mcp.WithString("title", mcp.Description("Short human-facing title for this session")),
		mcp.WithString("description", mcp.Description("Longer human-facing description for this session")),
	), setSessionMetaHandler(core))

	// docs/adr/0078 §8. Registered in every sidecar like the rest; core
	// refuses it unless the session's definition grants publish_event.
	s.AddTool(mcp.NewTool("publish_event",
		mcp.WithDescription("Hand work to whichever agent owns or subscribes to it, through the event bridge: an event of `type` on the thread `subject`, carrying `text`. Core records you as its author and how far it is from the person who started the chain; past a few hops it is refused. The receiving agent reads your text quoted. Only for definitions that grant it."),
		mcp.WithString("type", mcp.Required(), mcp.Description("Event type under dev.bnei.agent., e.g. dev.bnei.agent.registry.onboard")),
		mcp.WithString("subject", mcp.Required(), mcp.Description("The thread it is about, e.g. forge/<owner>/<repo>/pr/<n>")),
		mcp.WithString("text", mcp.Required(), mcp.Description("What the receiving agent needs to know and do")),
		mcp.WithString("idempotencyKey", mcp.Description("Optional: a retry with the same key publishes nothing new")),
	), publishEventHandler(core))

	// docs/adr/0082 slice 2. Registered in every sidecar like publish_event;
	// core refuses it unless the session's definition grants draft_card.
	s.AddTool(mcp.NewTool("draft_card",
		mcp.WithDescription("Put a choice to the owner as a decision card, when the choice is the owner's to make and has real options. It does not wait: it returns the card's id and you carry on or end your turn. The owner's choice arrives later as a new message. A card expires after 7 days with nothing done; a new card on the same subject replaces the open one. At most 10 new cards a day per definition; past that core refuses with core.card_budget. Only for definitions that grant it."),
		mcp.WithInputSchema[DraftCardArgs](),
	), draftCardHandler(core))

	// docs/adr/0082 slice 5. Registered in every sidecar like draft_card;
	// core refuses it unless the session's definition grants submit_review.
	s.AddTool(mcp.NewTool("submit_review",
		mcp.WithDescription("Post your review of the pull request this session is about, as a GitHub review on the PR head you reviewed. Submit one review per PR head: once it is posted you are done, so end the session. Decide the verdict first (approve, changes or comment) and write the body to support it. Inline comments must target lines that appear in the PR's diff; if GitHub refuses them, the review is posted with them folded into the body. On a PR the owner did not write, or from a fork, the review posts as a comment whatever the verdict. Only for definitions that grant it."),
		mcp.WithInputSchema[SubmitReviewArgs](),
	), submitReviewHandler(core))

	// docs/adr/0084 §6, a standing character's reach. Registered in every sidecar like submit_review; core refuses
	// each unless the session's definition grants it.
	s.AddTool(mcp.NewTool("spawn_worker",
		mcp.WithDescription("Start one single-shot run of a role on a repo, with `input` as its task. Returns its thread id at once: the run's end arrives later as a new message, or call wait_for_result. Never the foreman role. Core refuses a call that names a definition. Only for sessions that grant it."),
		mcp.WithString("role", mcp.Required(), mcp.Description("A role name, for example dev or reviewer")),
		mcp.WithString("repo", mcp.Required(), mcp.Description("The fleet repo the run works on")),
		mcp.WithString("input", mcp.Required(), mcp.Description("The run's task, complete in itself: it sees nothing of this conversation")),
	), spawnWorkerHandler(core))
	s.AddTool(mcp.NewTool("wait_for_result",
		mcp.WithDescription("Wait up to 60 seconds for a run you spawned to end. Answers only your own runs. state is done or failed (the final result), waiting (it asked a question), expired, or running (the wait ran out: not an error, do not loop). Only for definitions that grant it."),
		mcp.WithString("threadId", mcp.Required(), mcp.Description("The thread id spawn_worker returned")),
		mcp.WithNumber("waitSeconds", mcp.Description("0 to 60; 0 answers at once")),
	), waitForResultHandler(core))
	s.AddTool(mcp.NewTool("open_issue",
		mcp.WithDescription("Open a GitHub issue in a repo your definition owns. One line title, a body of at most 60000 characters. Returns the issue's URL. Only for definitions that grant it."),
		mcp.WithString("repo", mcp.Required(), mcp.Description("owner/name, one of your owned repos")),
		mcp.WithString("title", mcp.Required()),
		mcp.WithString("body"),
	), openIssueHandler(core))
	s.AddTool(mcp.NewTool("forge_list",
		mcp.WithDescription("List a repo's pull requests or issues on the forge: number, title, author, state, labels. A title written by an author the fleet does not trust comes back as \"[withheld: author <login>]\" (not an error): you never see an outsider's prose. Only for definitions that grant it."),
		mcp.WithString("repo", mcp.Required(), mcp.Description("owner/name")),
		mcp.WithString("kind", mcp.Required(), mcp.Description("pulls or issues")),
		mcp.WithString("state", mcp.Description("open (default), closed or all")),
	), direct("forge_list", forgeListHandler(core)))
	s.AddTool(mcp.NewTool("forge_read",
		mcp.WithDescription("Read one pull request or issue with its comments. The body, the title and every comment whose author the fleet does not trust come back as \"[withheld: author <login>]\" (not an error). Only for definitions that grant it."),
		mcp.WithString("repo", mcp.Required(), mcp.Description("owner/name")),
		mcp.WithString("kind", mcp.Required(), mcp.Description("pulls or issues")),
		mcp.WithNumber("number", mcp.Required()),
	), direct("forge_read", forgeReadHandler(core)))
	s.AddTool(mcp.NewTool("forge_ci",
		mcp.WithDescription("Read CI on the forge: kind runs (the 30 newest workflow runs: id, status, event, commit sha, created, trigger user, and the run's title and workflow) or statuses (needs ref, a commit sha or a branch without a slash: context, state, description). This forge has no jobs or job-log API, so there is no way to read a log. A run's title and workflow when an untrusted user, or a fork or untrusted pull request, triggered it, and a status description by an untrusted creator come back as \"[withheld: author untrusted]\" (not an error). Only for definitions that grant it."),
		mcp.WithString("repo", mcp.Required(), mcp.Description("owner/name")),
		mcp.WithString("kind", mcp.Required(), mcp.Description("runs or statuses")),
		mcp.WithString("ref"),
	), direct("forge_ci", forgeCIHandler(core)))
	s.AddTool(mcp.NewTool("forge_comment",
		mcp.WithDescription("Comment on a pull request or issue, as the fleet's bot. Refused unless its author is trusted. Returns the comment's URL. Only for definitions that grant it."),
		mcp.WithString("repo", mcp.Required(), mcp.Description("owner/name")),
		mcp.WithNumber("number", mcp.Required()),
		mcp.WithString("body", mcp.Required()),
	), forgeCommentHandler(core))

	s.AddTool(mcp.NewTool("query_metrics",
		mcp.WithDescription("Read cluster metrics from Prometheus with a read-only PromQL query, through core. Without start it is an instant query at now; with start it is a range query (at most 24h wide, step at least 15s, about 500 points per series). Returns Prometheus' own result JSON. Only for definitions that grant it."),
		mcp.WithString("query", mcp.Required(), mcp.Description("PromQL, at most 2000 characters")),
		mcp.WithString("start", mcp.Description("RFC3339; set it for a range query")),
		mcp.WithString("end", mcp.Description("RFC3339; default now")),
		mcp.WithNumber("step_seconds", mcp.Description("Range resolution in seconds (default 60, min 15)")),
	), direct("query_metrics", queryMetricsHandler(core)))

	s.AddTool(mcp.NewTool("speak",
		mcp.WithDescription("Say one line to the owner in the game: it appears in their browser at once and is not stored or sent anywhere else, and it does not wake anything. At most 20 lines per turn. delivered is false when the owner was not watching, so the line was dropped: say it again in your reply if it matters. Only for definitions that grant it."),
		mcp.WithString("text", mcp.Required(), mcp.Description("The line, at most 1000 characters")),
		mcp.WithString("face", mcp.Description("A short portrait label such as happy or worried: a-z, 0-9, - and _, at most 32")),
	), speakHandler(core))

	s.AddTool(mcp.NewTool("arrange",
		mcp.WithDescription("Show the owner something in the land, with no effect of its own: the page reads this call from your thread. Verb path lights the way to a place. Verb try tries one number of the land on the owner's own screen only (nothing is changed; only their hand presses So). Only for the voice."),
		mcp.WithString("verb", mcp.Required(), mcp.Enum("path", "try"), mcp.Description("path: light the way to a place; try: try one number on the owner's screen")),
		mcp.WithString("target", mcp.Required(), mcp.Description("path: the place: owner/repo, owner/repo#12 (a pull request), an app or a namespace. try: the name of a number, from the rows with tries: true in land-knobs.ts")),
		mcp.WithNumber("value", mcp.Description("try only: the number to try, inside that row's range")),
	), arrangeHandler(grantedBy(core, "arrange")))
	s.AddTool(mcp.NewTool("show",
		mcp.WithDescription("Show the owner a drawing instead of explaining, with no effect of its own: the page runs your world with Tinker's engine. The world is Tinker's own JSON (v 5: nodes, links, items, claims, mem, tick), checked by Tinker's loader; if it does not load, the loader's words come back so you can mend it and call again. One idea in about five things (at most 7 nodes, 6000 bytes). Everything shown is a what-if, never the real act: name who presses as a person or thing (\"you\", \"Anna\"), let the button say what they do (\"review it\", \"agrees\"), and make facts nouns (\"your review\"). Only for the voice."),
		mcp.WithString("name", mcp.Required(), mcp.Description("A short title of the drawing")),
		mcp.WithObject("world", mcp.Required(), mcp.Description("A Tinker world, as in the voice's example")),
	), showHandler(grantedBy(core, "show")))
	s.AddTool(mcp.NewTool("propose_work",
		mcp.WithDescription("Propose work for the owner to approve, with no effect of its own: nothing starts. The page shows the role, the repo and your exact brief on a tile; after the owner's yes the game opens the run. Only for the voice."),
		mcp.WithString("role", mcp.Required(), mcp.Enum("dev", "reviewer", "ops"), mcp.Description("Who does it: "+proposeRolesTrue)),
		mcp.WithString("repo", mcp.Required(), mcp.Description("The fleet repo it works on, a name or owner/name")),
		mcp.WithString("brief", mcp.Required(), mcp.Description("The exact order the worker will get, complete in itself, at most 4000 characters")),
	), proposeWorkHandler(grantedBy(core, "propose_work")))

	// Inter-agent coordination (docs/adr/0041). Registered statically for
	// the same reason run_command is: a resumed session must have them from
	// turn one, not only after some other call happens to register them.
	s.AddTool(mcp.NewTool("list_sessions",
		mcp.WithDescription("List the fleet's other sessions — task id, repo, description, status, and liveState. liveState is what tells you whether a session can be talked to: 'working' (busy), 'blocked' (waiting on a HUMAN decision — you must not try to answer for it), 'idle'/'done' (finished), 'stalled' (owes a reply and hasn't produced one), 'unknown' (pod starting), or '' (no live pod — prompting one warms it). Your own session is never listed."),
	), listSessionsHandler(core))

	s.AddTool(mcp.NewTool("prompt_agent",
		mcp.WithDescription("Send a message to another session, as yourself. It lands in that session's transcript attributed to you and warms its pod if idle. Use it to hand off work or ask a question of a session owning a different repo — not to chat. The target reads it fenced and marked as coming from another agent, and it cannot answer you by writing ordinary output — only by calling prompt_agent back — so be concrete and say what you need from it. A 'blocked' target is waiting on a human decision that is not yours to resolve: your message reaches it, but cannot answer that decision for it. REFUSED for your own session, and beyond a small relay depth so chains cannot loop. To get a reply, end your turn: the target's prompt_agent back to you arrives as a new message and warms you if you are idle. Do not loop on wait_for_agent."),
		mcp.WithString("sessionId", mcp.Required(), mcp.Description("Target session's task id, from list_sessions")),
		mcp.WithString("text", mcp.Required()),
	), promptSessionHandler(core))

	s.AddTool(mcp.NewTool("wait_for_agent",
		mcp.WithDescription(fmt.Sprintf("Wait up to %ds for another session to reach a liveness state — a single check, not a way to wait for a reply (a reply arrives as a new message; end your turn for it). With no `until`, waits for it to settle (idle, done, blocked, stalled). `until: blocked` returns when that session genuinely needs a human. Running out of time is not an error: the response reports timedOut plus the state actually reached, and 'still working' is a legitimate answer to act on — do not re-invoke in a loop.", blockingWaitMs/1000)),
		mcp.WithString("sessionId", mcp.Required()),
		mcp.WithString("until", mcp.Description("working | blocked | idle | done | stalled | unknown. Omit to wait for any settled state.")),
		mcp.WithNumber("afterSeq", mcp.Description("Only count a settled state once the target produces activity newer than this transcript seq. Filled in automatically from your last prompt_agent to the same target, so normally omit it — without it, waiting right after prompting can return the state held BEFORE your message landed.")),
	), waitForSessionHandler(core))

	s.AddTool(mcp.NewTool("view_logs",
		mcp.WithDescription("View recent logs from fleet components or deployed apps. Supports duration-based queries (duration) or explicit ranges (start_time/end_time, RFC3339). Your own session's logs are the \"worker\" component — including whatever your app writes to stdout, since it runs in this same pod. A role that reads every log (the voice) names the streams by labels instead of component: namespace, app_name, job, actions_task and labels (exact Loki labels: pod, container, host, unit, repo, role, ...), narrowed by contains (a word the line holds) and level; list=<label> (or list=labels) says which names exist, within the labels given, so ask it before guessing a name. Machines and CI are jobs (journal, pihole-ftl, forgejo-actions with labels repo); an empty answer says whether the name does not exist or nothing matched. Plain lines work like JSON ones."),
		mcp.WithString("component", mcp.Description("Which component: worker|sidecar|core|provisioner|app. Required unless job is set.")),
		mcp.WithString("job", mcp.Description("An off-cluster Loki job, only forgejo-actions (a role session's CI log), instead of component and namespace. Needs actions_task; level, component and app_name are refused with it.")),
		mcp.WithString("actions_task", mcp.Description("With job=forgejo-actions: the Forgejo Actions task id (digits), from the alert's log hint. A role session passes instead the 40-hex head_sha of a run from forge_ci (kind runs): it gets the logs of every job of that run of its own repo, if the run is trusted. Required with job.")),
		mcp.WithString("app_name", mcp.Description("For component=app, the deployed app's name — usually this task's own repo name. Repos are dashboard-managed (docs/adr/0028), so there is no fixed list.")),
		mcp.WithString("namespace", mcp.Description("Kubernetes namespace (default with component: agent-fleet, use 'default' for deployed apps)")),
		mcp.WithObject("labels", mcp.Description("The voice's: exact Loki stream labels to read, for example {\"pod\": \"...\", \"container\": \"sidecar\"} or {\"job\": \"forgejo-actions\", \"repo\": \"owner/name\"}. Used instead of component.")),
		mcp.WithString("contains", mcp.Description("The voice's: only lines that contain this word (literal, case-sensitive)")),
		mcp.WithString("list", mcp.Description("The voice's: instead of lines, list the values of this label (namespace, app, pod, container, job, host, unit, repo, ...) in the window and the labels given; \"labels\" lists the label names.")),
		mcp.WithString("level", mcp.Description("Filter by level: debug|info|warn|error (default: all)")),
		mcp.WithString("duration", mcp.Description("How far back: 1h|30m|6h|24h (default: 1h) - ignored if start_time is set")),
		mcp.WithNumber("limit", mcp.Description("Max entries to return (default 50, max 1000)")),
		mcp.WithBoolean("full", mcp.Description("A line is cut at 500 characters and the answer says so; full=true returns whole lines (up to 4000), so narrow limit or the time range with it.")),
		mcp.WithString("start_time", mcp.Description("Optional: RFC3339 timestamp (e.g., '2024-01-15T10:30:00Z') - overrides duration")),
		mcp.WithString("end_time", mcp.Description("Optional: RFC3339 timestamp (default: now)")),
	), direct("view_logs", viewLogsHandler(core)))

	// The proxied Playwright tools are gone with the pod they proxied to.
	// Playwright now runs in this pod on localhost, registered by the worker as
	// a second `mcpServers` entry in its query() call — so the agent talks to
	// the real server directly.
	//
	// That deletes the entire class of failure docs/adr/0044 documented: no
	// embedded tool-list snapshot to drift from the installed version, no
	// registration racing a pod that is still starting, and no proxy hop to
	// swallow an error into an empty result. It also deletes the reason the
	// snapshot existed — a tool the agent cannot see is a tool that does not
	// exist, and the SDK handles a locally-configured MCP server's tool list
	// itself.
	return s
}

// Per-result caps for the two tools here that can return arbitrarily much
// (ADR-0046). Neither is bounded by anything upstream: view_logs' limit is
// an entry count, not a byte count, and a structured log line has no length
// bound at all; wait_for_messages returns whatever text a human or another
// session wrote.
//
// This matters more here than it would in a normal MCP server because
// nothing downstream ever sheds these bytes again: Claude Code's
// microcompaction operates on a hardcoded built-in tool set and never
// touches MCP results, so every one of these stays in the session verbatim
// until auto-compact summarizes the entire conversation.
const (
	maxLogsBytes         = 15000
	maxMessageEntryBytes = 2000
)

// truncate cuts s to max bytes and appends note, which must tell the caller
// how to get the rest. Claude Code's own MCP truncation notice reads "If
// this MCP server provides pagination or filtering tools, use them to
// retrieve specific portions of the data" — that instruction is addressed
// to this function. A cap without a stated way back leaves the agent
// working from partial data without knowing it, which is a worse failure
// than a large context.
func truncate(s string, max int, note string) string {
	if len(s) <= max {
		return s
	}
	return fmt.Sprintf("%s\n\n[OUTPUT TRUNCATED - first %d of %d bytes shown] %s", s[:max], max, len(s), note)
}

// sendMessageHandler writes one transcript entry through core and returns
// the cursor a caller should resume from.
func sendMessageHandler(core *coreclient.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// Always "agent": core refuses a pod authoring as anyone else, since
		// the worker obeys "human" and "session" entries (docs/adr/0064).
		const from = "agent"
		text := req.GetString("text", "")
		msgType := req.GetString("type", "")
		idempotencyKey := req.GetString("idempotencyKey", "")
		if text == "" {
			return mcp.NewToolResultError("text is required"), nil
		}
		slog.Info("mcp send_message", "from", from, "type", msgType)
		seq, err := core.SendMessage(ctx, from, text, stringToProtoType(msgType), idempotencyKey)
		if err != nil {
			slog.Error("mcp send_message", "error", err)
			return nil, fmt.Errorf("send_message: %w", err)
		}
		// nextIndex (seq+1) is the exclusive cursor a caller should use for
		// wait_for_messages' sinceIndex — that tool's own sinceIndex is
		// inclusive, so passing this message's raw seq back would echo this
		// same message to its own sender.
		body, _ := json.Marshal(map[string]int64{"index": seq, "nextIndex": seq + 1})
		return mcp.NewToolResultText(string(body)), nil
	}
}

// MessageWaiter is narrowed for the same reason as QuestionAsker: the test
// pins the wait it sends to core.
type MessageWaiter interface {
	WaitForMessages(ctx context.Context, sinceSeq int64, timeoutMs int32) ([]*agentfleetv1.TranscriptEntry, int64, error)
}

func waitForMessagesHandler(core MessageWaiter) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		sinceIndex := int64(req.GetInt("sinceIndex", 0))
		slog.Debug("mcp wait_for_messages", "sinceIndex", sinceIndex)
		entries, nextSeq, err := core.WaitForMessages(ctx, sinceIndex, blockingWaitMs)
		if err != nil {
			slog.Error("mcp wait_for_messages", "error", err)
			return nil, fmt.Errorf("wait_for_messages: %w", err)
		}
		messages := make([]map[string]any, 0, len(entries))
		for _, e := range entries {
			// Per entry, not per batch: one pasted stack trace shouldn't
			// crowd out the five short directives that came after it.
			text := truncate(e.GetText(), maxMessageEntryBytes,
				"This one message was long; the rest of the batch is intact. Ask the sender to re-send the specific part you need.")
			m := map[string]any{"from": e.GetFrom(), "text": text, "type": protoTypeToString(e.GetType())}
			// Who wrote it, in a shared thread (docs/adr/0067 §3).
			if a := e.GetAuthorName(); a != "" {
				m["author"] = a
			}
			messages = append(messages, m)
		}
		body, _ := json.Marshal(map[string]any{"messages": messages, "nextIndex": nextSeq})
		return mcp.NewToolResultText(string(body)), nil
	}
}

// MemoryWriter is *memory.Store's slice, so a test needs no git.
type MemoryWriter interface {
	WriteAs(quarantine bool, rel, content string) (string, error)
}

// MemoryAuthorizer is *coreclient.Client's slice: core reads the stored trust set and says where a write may go.
type MemoryAuthorizer interface {
	AuthorizeMemoryWrite(ctx context.Context) (quarantine bool, err error)
}

func memoryWriteHandler(core MemoryAuthorizer, mem MemoryWriter) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		path, content := req.GetString("path", ""), req.GetString("content", "")
		if path == "" {
			return mcp.NewToolResultError("path is required"), nil
		}
		slog.Info("mcp memory_write", "path", path)
		// Core decides from the stored set; the pod's own env is only a cross-check.
		quarantine, err := core.AuthorizeMemoryWrite(ctx)
		if err != nil {
			slog.Error("mcp memory_write refused by core", "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}
		if _, err := mem.WriteAs(quarantine, path, content); err != nil {
			slog.Error("mcp memory_write", "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(`{"status":"committed"}`), nil
	}
}

func journalWriteHandler(core *coreclient.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		repo := req.GetString("repo", "")
		note := req.GetString("note", "")
		if repo == "" || note == "" {
			return mcp.NewToolResultError("repo and note are required"), nil
		}
		payload, err := json.Marshal(map[string]string{"note": note})
		if err != nil {
			return nil, fmt.Errorf("journal_write: marshal note: %w", err)
		}
		slog.Info("mcp journal_write", "repo", repo)
		if err := core.AppendJournal(ctx, repo, "worker", "agent_note", string(payload)); err != nil {
			slog.Error("mcp journal_write", "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(`{"status":"written"}`), nil
	}
}

// setSessionMetaHandler relabels this pod's own session. An empty/omitted arg
// becomes a nil pointer downstream, which UpdateMeta's COALESCE leaves
// unchanged — so a caller can set just a title without wiping the description.
func setSessionMetaHandler(core *coreclient.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		title := req.GetString("title", "")
		description := req.GetString("description", "")
		var titlePtr, descPtr *string
		if title != "" {
			titlePtr = &title
		}
		if description != "" {
			descPtr = &description
		}
		if titlePtr == nil && descPtr == nil {
			return mcp.NewToolResultError("provide at least one of title or description"), nil
		}
		slog.Info("mcp set_session_meta", "hasTitle", titlePtr != nil, "hasDescription", descPtr != nil)
		if err := core.UpdateSessionMeta(ctx, titlePtr, descPtr); err != nil {
			slog.Error("mcp set_session_meta", "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(`{"status":"updated"}`), nil
	}
}

// EventPublisher is publish_event's slice of *coreclient.Client.
type EventPublisher interface {
	PublishEvent(ctx context.Context, typ, subject, text, key string) (*agentfleetv1.PublishEventResponse, error)
}

func publishEventHandler(core EventPublisher) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		typ, subject, text := req.GetString("type", ""), req.GetString("subject", ""), req.GetString("text", "")
		if typ == "" || subject == "" || text == "" {
			return mcp.NewToolResultError("type, subject and text are required"), nil
		}
		res, err := core.PublishEvent(ctx, typ, subject, text, req.GetString("idempotencyKey", ""))
		if err != nil {
			slog.Error("mcp publish_event", "type", typ, "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}
		slog.Info("mcp publish_event", "type", typ, "id", res.GetId(), "hops", res.GetHops(), "trusted", res.GetTrusted())
		b, _ := json.Marshal(map[string]any{"id": res.GetId(), "trusted": res.GetTrusted(), "hops": res.GetHops()})
		return mcp.NewToolResultText(string(b)), nil
	}
}

// CardDrafter is draft_card's slice of *coreclient.Client.
type CardDrafter interface {
	DraftCard(ctx context.Context, req *agentfleetv1.DraftCardRequest) (*agentfleetv1.DraftCardResponse, error)
}

func draftCardHandler(core CardDrafter) server.ToolHandlerFunc {
	return mcp.NewTypedToolHandler(func(ctx context.Context, _ mcp.CallToolRequest, args DraftCardArgs) (*mcp.CallToolResult, error) {
		opts := make([]*agentfleetv1.CardOption, len(args.Options))
		for i, o := range args.Options {
			opts[i] = &agentfleetv1.CardOption{
				Label: o.Label, Effect: &agentfleetv1.CardEffect{Verb: o.Effect.Verb},
				Reversible: o.Reversible, Recommended: o.Recommended,
			}
		}
		res, err := core.DraftCard(ctx, &agentfleetv1.DraftCardRequest{
			Ask:            args.Ask,
			Subject:        &agentfleetv1.CardSubject{Repo: args.Subject.Repo, Kind: args.Subject.Kind, Number: args.Subject.Number},
			Options:        opts,
			WriteOwn:       args.WriteOwn,
			IdempotencyKey: args.IdempotencyKey,
		})
		if err != nil {
			// Core's message carries the reason, and for the budget its key
			// ("core.card_budget: ..."), so the agent reads it as-is.
			slog.Error("mcp draft_card", "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}
		slog.Info("mcp draft_card", "decision", res.GetDecisionId())
		b, _ := json.Marshal(map[string]string{"decisionId": res.GetDecisionId(), "expiresAt": res.GetExpiresAt(), "status": "open"})
		return mcp.NewToolResultText(string(b)), nil
	})
}

// Reviewer is submit_review's slice of *coreclient.Client.
type Reviewer interface {
	SubmitReview(ctx context.Context, req *agentfleetv1.SubmitReviewRequest) (*agentfleetv1.SubmitReviewResponse, error)
}

func submitReviewHandler(core Reviewer) server.ToolHandlerFunc {
	return mcp.NewTypedToolHandler(func(ctx context.Context, _ mcp.CallToolRequest, args SubmitReviewArgs) (*mcp.CallToolResult, error) {
		comments := make([]*agentfleetv1.ReviewComment, len(args.Comments))
		for i, c := range args.Comments {
			comments[i] = &agentfleetv1.ReviewComment{Path: c.Path, Line: c.Line, Body: c.Body}
		}
		res, err := core.SubmitReview(ctx, &agentfleetv1.SubmitReviewRequest{
			Repo: args.Repo, Pr: args.PR, HeadSha: args.HeadSha,
			Verdict: args.Verdict, Body: args.Body, Comments: comments,
		})
		if err != nil {
			slog.Error("mcp submit_review", "repo", args.Repo, "pr", args.PR, "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}
		slog.Info("mcp submit_review", "repo", args.Repo, "pr", args.PR, "event", res.GetEvent())
		b, _ := json.Marshal(map[string]string{"reviewUrl": res.GetReviewUrl(), "event": res.GetEvent()})
		return mcp.NewToolResultText(string(b)), nil
	})
}

// Reach is spawn_worker, wait_for_result, open_issue, speak and query_metrics' slice of *coreclient.Client.
type Reach interface {
	SpawnWorker(ctx context.Context, role, repo, input, key string) (*agentfleetv1.SpawnWorkerResponse, error)
	WaitForResult(ctx context.Context, threadID string, waitSeconds int32) (*agentfleetv1.WaitForResultResponse, error)
	OpenIssue(ctx context.Context, repo, title, body, key string) (*agentfleetv1.OpenIssueResponse, error)
	ForgeList(ctx context.Context, repo, kind, state string) (*agentfleetv1.ListForgeItemsResponse, error)
	ForgeRead(ctx context.Context, repo, kind string, number int64) (*agentfleetv1.ReadForgeItemResponse, error)
	ForgeComment(ctx context.Context, repo string, number int64, body, key string) (*agentfleetv1.CommentForgeItemResponse, error)
	ForgeCI(ctx context.Context, repo, kind, ref string) (*agentfleetv1.ReadForgeCIResponse, error)
	Speak(ctx context.Context, text, face, key string) (bool, error)
	QueryMetrics(ctx context.Context, query, start, end string, stepSeconds int32) (string, error)
}

func spawnWorkerHandler(core Reach) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		role, repo, input := req.GetString("role", ""), req.GetString("repo", ""), req.GetString("input", "")
		if role == "" || repo == "" || input == "" {
			return mcp.NewToolResultError("role, repo and input are required"), nil
		}
		res, err := core.SpawnWorker(ctx, role, repo, input, "")
		if err != nil {
			slog.Error("mcp spawn_worker", "role", role, "repo", repo, "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}
		slog.Info("mcp spawn_worker", "role", role, "repo", repo, "thread", res.GetThreadId())
		b, _ := json.Marshal(map[string]string{"threadId": res.GetThreadId()})
		return mcp.NewToolResultText(string(b)), nil
	}
}

func waitForResultHandler(core Reach) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id := req.GetString("threadId", "")
		if id == "" {
			return mcp.NewToolResultError("threadId is required"), nil
		}
		res, err := core.WaitForResult(ctx, id, int32(req.GetInt("waitSeconds", 0)))
		if err != nil {
			slog.Error("mcp wait_for_result", "thread", id, "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}
		out := map[string]any{"state": res.GetState()}
		if v := res.GetResultText(); v != "" {
			out["resultText"] = truncate(v, maxResultBytes, "The run's result is longer than this tool returns.")
		}
		if v := res.GetStructuredOutput(); v != "" {
			out["structuredOutput"] = v
		}
		if v := res.GetError(); v != nil {
			out["error"] = map[string]string{"code": v.GetCode(), "message": v.GetMessage()}
		}
		b, _ := json.Marshal(out)
		return mcp.NewToolResultText(string(b)), nil
	}
}

func openIssueHandler(core Reach) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		repo, title := req.GetString("repo", ""), req.GetString("title", "")
		if repo == "" || title == "" {
			return mcp.NewToolResultError("repo and title are required"), nil
		}
		res, err := core.OpenIssue(ctx, repo, title, req.GetString("body", ""), "")
		if err != nil {
			slog.Error("mcp open_issue", "repo", repo, "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}
		slog.Info("mcp open_issue", "repo", repo, "url", res.GetUrl())
		b, _ := json.Marshal(map[string]string{"url": res.GetUrl()})
		return mcp.NewToolResultText(string(b)), nil
	}
}

func forgeListHandler(core Reach) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		repo, kind := req.GetString("repo", ""), req.GetString("kind", "")
		if repo == "" || kind == "" {
			return mcp.NewToolResultError("repo and kind are required"), nil
		}
		res, err := core.ForgeList(ctx, repo, kind, req.GetString("state", ""))
		if err != nil {
			slog.Error("mcp forge_list", "repo", repo, "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}
		b, _ := json.Marshal(map[string]any{"items": res.GetItems()})
		return mcp.NewToolResultText(truncate(string(b), maxResultBytes, "The list is longer than this tool returns; ask for a narrower state.")), nil
	}
}

func forgeReadHandler(core Reach) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		repo, kind, n := req.GetString("repo", ""), req.GetString("kind", ""), int64(req.GetInt("number", 0))
		if repo == "" || kind == "" || n <= 0 {
			return mcp.NewToolResultError("repo, kind and number are required"), nil
		}
		res, err := core.ForgeRead(ctx, repo, kind, n)
		if err != nil {
			slog.Error("mcp forge_read", "repo", repo, "number", n, "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}
		b, _ := json.Marshal(res.GetItem())
		return mcp.NewToolResultText(truncate(string(b), maxResultBytes, "The thread is longer than this tool returns.")), nil
	}
}

func forgeCIHandler(core Reach) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		repo, kind := req.GetString("repo", ""), req.GetString("kind", "")
		if repo == "" || kind == "" {
			return mcp.NewToolResultError("repo and kind are required"), nil
		}
		res, err := core.ForgeCI(ctx, repo, kind, req.GetString("ref", ""))
		if err != nil {
			slog.Error("mcp forge_ci", "repo", repo, "kind", kind, "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}
		b, _ := json.Marshal(res)
		return mcp.NewToolResultText(truncate(string(b), maxResultBytes, "The answer is longer than this tool returns.")), nil
	}
}

func forgeCommentHandler(core Reach) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		repo, body, n := req.GetString("repo", ""), req.GetString("body", ""), int64(req.GetInt("number", 0))
		if repo == "" || body == "" || n <= 0 {
			return mcp.NewToolResultError("repo, number and body are required"), nil
		}
		res, err := core.ForgeComment(ctx, repo, n, body, "")
		if err != nil {
			slog.Error("mcp forge_comment", "repo", repo, "number", n, "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}
		slog.Info("mcp forge_comment", "repo", repo, "number", n, "url", res.GetUrl())
		b, _ := json.Marshal(map[string]string{"url": res.GetUrl()})
		return mcp.NewToolResultText(string(b)), nil
	}
}

func queryMetricsHandler(core Reach) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		q := req.GetString("query", "")
		if q == "" {
			return mcp.NewToolResultError("query is required"), nil
		}
		out, err := core.QueryMetrics(ctx, q, req.GetString("start", ""), req.GetString("end", ""), int32(req.GetInt("step_seconds", 0)))
		if err != nil {
			slog.Error("mcp query_metrics", "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(truncate(out, maxResultBytes, "Narrow the query: aggregate with sum/avg by, a shorter range or a coarser step_seconds.")), nil
	}
}

func speakHandler(core Reach) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		text := req.GetString("text", "")
		if text == "" {
			return mcp.NewToolResultError("text is required"), nil
		}
		delivered, err := core.Speak(ctx, text, req.GetString("face", ""), "")
		if err != nil {
			slog.Error("mcp speak", "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}
		b, _ := json.Marshal(map[string]bool{"delivered": delivered})
		return mcp.NewToolResultText(string(b)), nil
	}
}

// maxResultBytes bounds a spawned run's text in wait_for_result (ADR-0046: cap every unbounded tool result).
const maxResultBytes = 15000

// maxJournalBytes caps journal_search's result the way maxLogsBytes caps
// view_logs (ADR-0046: cap every unbounded tool result at the source, and
// never cap without returning a way to reach the rest).
//
// This tool needed no cap while repo and query were mandatory — the worst
// case was one repo's matches for a term. Making both optional made "every
// entry, every repo, a week wide" expressible in one call, and the first
// live call of the widened tool returned 75 KB and blew the context budget
// outright. The row cap (limit, max 500) does not bound bytes: an entry
// carries an arbitrary payload_json.
const maxJournalBytes = 15000

// JournalSearcher is journal_search's slice of *coreclient.Client, same
// narrow-interface-for-testability shape as LogViewer below.
type JournalSearcher interface {
	SearchJournal(ctx context.Context, s coreclient.JournalSearch) ([]*agentfleetv1.JournalEntry, error)
}

func journalSearchHandler(core JournalSearcher) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// Every param is optional. No args at all = the latest 20 entries
		// across every repo, which is a useful default and the query the
		// weekly-rundown case (issue #198) actually needs: relevance ranking
		// cannot answer "what happened last week" about entries nobody has
		// read yet.
		s := coreclient.JournalSearch{
			Repo:  req.GetString("repo", ""),
			Query: req.GetString("query", ""),
			Since: req.GetString("since", ""),
			Until: req.GetString("until", ""),
			Limit: int32(req.GetInt("limit", 20)),
		}
		slog.Info("mcp journal_search", "repo", s.Repo, "query", s.Query, "since", s.Since, "until", s.Until)
		entries, err := core.SearchJournal(ctx, s)
		if err != nil {
			slog.Error("mcp journal_search", "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}

		// Trim whole entries rather than bytes: truncate() would cut mid-JSON
		// and hand back something no caller can parse. Entries arrive
		// newest-first, so dropping the tail keeps the recent end — the same
		// reasoning that made the ordering newest-first in the first place.
		out := make([]map[string]any, 0, len(entries))
		size := 0
		for _, e := range entries {
			// repo is in the result now: with repo optional, an entry whose
			// repo the caller cannot see is not usable.
			m := map[string]any{
				"id": e.GetId(), "repo": e.GetRepo(),
				"actor": e.GetActor(), "eventType": e.GetEventType(),
				"payloadJson": e.GetPayloadJson(), "createdAt": e.GetCreatedAt(),
			}
			b, marshalErr := json.Marshal(m)
			if marshalErr != nil {
				continue
			}
			if len(out) > 0 && size+len(b) > maxJournalBytes {
				break
			}
			size += len(b)
			out = append(out, m)
		}

		result := map[string]any{"entries": out}
		if dropped := len(entries) - len(out); dropped > 0 {
			// A cap without a stated way back leaves the agent working from
			// partial data without knowing it — worse than a large context.
			result["truncated"] = fmt.Sprintf(
				"%d further entries matched and were dropped to fit ~%d bytes. Narrow the query rather than re-running it as-is: set `repo`, tighten `since`/`until`, add a `query`, or lower `limit`. Entries are newest-first, so what you have is the recent end of the match.",
				dropped, maxJournalBytes)
		}
		body, _ := json.Marshal(result)
		return mcp.NewToolResultText(string(body)), nil
	}
}

// QuestionAsker is the one call this handler needs, narrowed so the
// cancelled-wait branch below is testable — same shape as JournalSearcher and
// LogViewer above.
type QuestionAsker interface {
	AskUserQuestion(ctx context.Context, questionsJSON string, timeoutMs int32) (bool, string, string, error)
}

func askUserQuestionHandler(core QuestionAsker) func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return mcp.NewTypedToolHandler(func(ctx context.Context, _ mcp.CallToolRequest, args AskUserQuestionArgs) (*mcp.CallToolResult, error) {
		if len(args.Questions) == 0 {
			return mcp.NewToolResultError("at least one question is required"), nil
		}
		payload, err := json.Marshal(map[string]any{"questions": args.Questions})
		if err != nil {
			return nil, fmt.Errorf("AskUserQuestion: marshal questions: %w", err)
		}
		slog.Info("mcp AskUserQuestion", "questions", len(args.Questions))
		answered, answersJSON, decisionID, err := core.AskUserQuestion(ctx, string(payload), blockingWaitMs)
		if err != nil {
			// A cancelled or expired wait is the PENDING case, not a failure.
			// The question row was appended before the poll began and is
			// durable, so "we stopped waiting" and "the tool failed" are
			// different claims — and reporting the second one is what made an
			// agent abandon the tool. Narrow on purpose: core being
			// unreachable must still surface as a real tool error.
			if code := status.Code(err); code == codes.Canceled || code == codes.DeadlineExceeded {
				slog.Info("mcp AskUserQuestion: wait ended, question still live", "code", code)
				return mcp.NewToolResultText(pendingQuestionBody("")), nil
			}
			slog.Error("mcp AskUserQuestion", "error", err)
			return nil, fmt.Errorf("AskUserQuestion: %w", err)
		}
		if answered {
			return mcp.NewToolResultText(answersJSON), nil
		}
		// Not answered within blockingWaitMs. The question row is durable and the
		// card stays live on the dashboard; the human's answer is delivered
		// as a normal message when it lands (worker feeds the "answer" entry
		// as a turn — see worker/src/session.ts), surviving a pod
		// idle-teardown and warm. So the agent must END ITS TURN here, not
		// re-invoke: re-invoking burns tokens polling for something that
		// arrives on its own.
		return mcp.NewToolResultText(pendingQuestionBody(decisionID)), nil
	})
}

// pendingQuestionBody is the pending reply, naming the question's decision
// when core said which (docs/adr/0082 §5: "pending, decision <id>").
func pendingQuestionBody(decisionID string) string {
	body := map[string]string{
		"status": "pending",
		"note":   "Question is live and durable. Do NOT call again — do what does not need the answer, or end your turn. The answer arrives as a message when the human replies, even after a restart.",
	}
	if decisionID != "" {
		body["decision"] = decisionID
	}
	b, _ := json.Marshal(body)
	return string(b)
}

// exposeHandler publishes a port from this pod at a public HTTPS URL.
//
// The agent starts its own server with Bash and then asks for a URL, rather
// than the fleet knowing how to start the app. That is the whole of what
// replaced the recipe system (docs/adr/0048 §6): three tables, an override
// approval gate and an ingredient-env mechanism existed so the platform could
// answer "how do I run this repo" — a question `cat package.json` answers, for
// a reader who is already sitting in the repo.
//
// Routed through core to the provisioner because creating a Service and an
// IngressRoute needs cluster RBAC, and this pod holds none by design.
func exposeHandler(core *coreclient.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		port := req.GetInt("port", 0)
		if port <= 0 || port > 65535 {
			return mcp.NewToolResultError("port must be between 1 and 65535"), nil
		}
		slog.Info("mcp expose", "port", port)
		url, err := core.Expose(ctx, int32(port))
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("expose: %v", err)), nil
		}
		// The URL alone, with the caveat that made docs/adr/0044 an incident:
		// a route existing is not a server answering. If the agent's process
		// is not actually listening on 0.0.0.0, this returns a URL that 502s,
		// and only the agent can tell the difference.
		body, _ := json.Marshal(map[string]string{
			"url":  url,
			"note": "The route exists; that is not the same as your server answering. Check it yourself before reporting it as working.",
		})
		return mcp.NewToolResultText(string(body)), nil
	}
}

func unexposeHandler(core *coreclient.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		slog.Info("mcp unexpose")
		if err := core.Unexpose(ctx); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("unexpose: %v", err)), nil
		}
		return mcp.NewToolResultText("unexposed"), nil
	}
}

// requestServiceHandler provisions or reuses a shared Postgres/Redis.
//
// The one capability that stays fleet-side after the sandbox merge, and it
// stays for a specific reason rather than by omission: it needs cluster RBAC.
// Everything else the recipe system did was the fleet reading the repo on the
// agent's behalf, which the agent can do better because it is already there.
func requestServiceHandler(core *coreclient.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		kind := req.GetString("kind", "")
		if kind != "postgres" && kind != "redis" {
			return mcp.NewToolResultError(`kind must be "postgres" or "redis"`), nil
		}
		slog.Info("mcp request_service", "kind", kind)
		dsn, err := core.RequestService(ctx, kind)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("request_service: %v", err)), nil
		}
		body, _ := json.Marshal(map[string]string{
			"kind": kind,
			"dsn":  dsn,
			"note": "Shared per repo, not per session — another session on this repo may be using it too.",
		})
		return mcp.NewToolResultText(string(body)), nil
	}
}

func listSharedFilesHandler(core *coreclient.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		slog.Info("mcp list_shared_files")
		files, err := core.ListFiles(ctx)
		if err != nil {
			slog.Error("mcp list_shared_files", "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}
		out := make([]map[string]any, 0, len(files))
		for _, f := range files {
			out = append(out, map[string]any{
				"key": f.GetKey(), "sizeBytes": f.GetSizeBytes(),
				"lastModified": f.GetLastModified(), "contentType": f.GetContentType(),
			})
		}
		body, _ := json.Marshal(map[string]any{"files": out})
		return mcp.NewToolResultText(string(body)), nil
	}
}

func getSharedFileUploadURLHandler(core *coreclient.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		filename := req.GetString("filename", "")
		contentType := req.GetString("contentType", "")
		if filename == "" {
			return mcp.NewToolResultError("filename is required"), nil
		}
		slog.Info("mcp get_shared_file_upload_url", "filename", filename)
		uploadURL, key, expiresAt, err := core.GetFileUploadURL(ctx, filename, contentType)
		if err != nil {
			slog.Error("mcp get_shared_file_upload_url", "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}
		body, _ := json.Marshal(map[string]string{"uploadUrl": uploadURL, "key": key, "expiresAt": expiresAt})
		return mcp.NewToolResultText(string(body)), nil
	}
}

func getSharedFileDownloadURLHandler(core *coreclient.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		key := req.GetString("key", "")
		if key == "" {
			return mcp.NewToolResultError("key is required"), nil
		}
		slog.Info("mcp get_shared_file_download_url", "key", key)
		downloadURL, expiresAt, err := core.GetFileDownloadURL(ctx, key)
		if err != nil {
			slog.Error("mcp get_shared_file_download_url", "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}
		body, _ := json.Marshal(map[string]string{"downloadUrl": downloadURL, "expiresAt": expiresAt})
		return mcp.NewToolResultText(string(body)), nil
	}
}

func deleteSharedFileHandler(core *coreclient.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		key := req.GetString("key", "")
		if key == "" {
			return mcp.NewToolResultError("key is required"), nil
		}
		slog.Info("mcp delete_shared_file", "key", key)
		if err := core.DeleteFile(ctx, key); err != nil {
			slog.Error("mcp delete_shared_file", "error", err)
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(`{"status":"deleted"}`), nil
	}
}

func stringToProtoType(s string) agentfleetv1.TranscriptEntryType {
	switch s {
	case "discussion":
		return agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_DISCUSSION
	case "approve":
		return agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_APPROVE
	case "abort":
		return agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_ABORT
	case "question":
		return agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_QUESTION
	case "answer":
		return agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_ANSWER
	default:
		return agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_UNSPECIFIED
	}
}

func protoTypeToString(t agentfleetv1.TranscriptEntryType) string {
	switch t {
	case agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_DISCUSSION:
		return "discussion"
	case agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_APPROVE:
		return "approve"
	case agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_ABORT:
		return "abort"
	case agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_QUESTION:
		return "question"
	case agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_ANSWER:
		return "answer"
	default:
		return ""
	}
}

// LogViewer is the interface for viewing logs. Implemented by *coreclient.Client and mockable in tests.
type LogViewer interface {
	ViewLogs(ctx context.Context, component, appName, namespace, level, duration string, limit int32, startTime, endTime, job, actionsTask string) (string, error)
}

// LogViewerFull is a LogViewer that can also ask for whole lines and returns the whole-line twin of what it cut.
type LogViewerFull interface {
	ViewLogsFull(ctx context.Context, component, appName, namespace, level, duration string, limit int32, startTime, endTime, job, actionsTask string, full bool) (text, whole string, err error)
}

// LogViewerLabels is a LogViewer that can also read by labels, a word, or a list of what exists (the voice's reach).
type LogViewerLabels interface {
	ViewLogsBy(ctx context.Context, req *agentfleetv1.ViewLogsRequest) (text, whole string, err error)
}

func viewLogsHandler(core LogViewer) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		component := req.GetString("component", "")
		job, actionsTask := req.GetString("job", ""), req.GetString("actions_task", "")
		labels := map[string]string{}
		given, _ := req.GetArguments()["labels"].(map[string]any)
		for k, v := range given {
			s, ok := v.(string)
			if !ok {
				return mcp.NewToolResultError(fmt.Sprintf("labels.%s must be a string", k)), nil
			}
			labels[k] = s
		}
		contains, list := req.GetString("contains", ""), req.GetString("list", "")
		if component == "" && job == "" && len(labels) == 0 && req.GetString("namespace", "") == "" && req.GetString("app_name", "") == "" && list == "" {
			return mcp.NewToolResultError("component (or job, labels, list) is required"), nil
		}

		appName := req.GetString("app_name", "")
		namespace := req.GetString("namespace", "")
		if namespace == "" && component != "" {
			namespace = "agent-fleet"
		}
		if job != "" {
			namespace = "" // a job has no namespace
		}
		level := req.GetString("level", "")
		duration := req.GetString("duration", "1h")
		limit := int32(req.GetInt("limit", 50))
		startTime := req.GetString("start_time", "")
		endTime := req.GetString("end_time", "")

		slog.Info("mcp view_logs", "component", component, "namespace", namespace, "level", level, "duration", duration, "start_time", startTime, "end_time", endTime)

		var logsText string
		var err error
		if lv, ok := core.(LogViewerLabels); ok {
			var whole string
			logsText, whole, err = lv.ViewLogsBy(ctx, &agentfleetv1.ViewLogsRequest{
				Component: component, AppName: appName, Namespace: namespace, Level: level, Duration: duration, Limit: limit,
				StartTime: startTime, EndTime: endTime, Job: job, ActionsTask: actionsTask, Full: req.GetBool("full", false),
				Contains: contains, Labels: labels, List: list,
			})
			offerWhole(ctx, whole) // for a record of this read, never for the model
		} else if lv, ok := core.(LogViewerFull); ok {
			var whole string
			logsText, whole, err = lv.ViewLogsFull(ctx, component, appName, namespace, level, duration, limit, startTime, endTime, job, actionsTask, req.GetBool("full", false))
			offerWhole(ctx, whole) // for a record of this read, never for the model
		} else {
			logsText, err = core.ViewLogs(ctx, component, appName, namespace, level, duration, limit, startTime, endTime, job, actionsTask)
		}
		if err != nil {
			slog.Error("mcp view_logs", "error", err)
			return nil, fmt.Errorf("view_logs: %w", err)
		}

		// view_logs already has the filtering tools the truncation notice
		// should point at — limit, level, duration, start_time/end_time. No
		// offset cursor is added here on purpose: narrowing the window or
		// the level is how you actually page logs, and a cursor would mean a
		// proto change plus a core change to buy nothing the existing
		// parameters don't already do.
		return mcp.NewToolResultText(truncate(logsText, maxLogsBytes,
			"Narrow the query rather than re-running it as-is: lower `limit`, raise `level`, shorten `duration`, or set `start_time`/`end_time` around the window you care about.")), nil
	}
}

// grantFilter narrows tools/list to the role's sidecarTools, so the model
// is never offered a tool it would only be denied (a weaker model calls whatever
// is listed, and each denial costs a turn). mcp-go also runs the filter on
// tools/call, so an ungranted tool is neither listed nor callable here; core's
// definitionMethods and the worker's canUseTool still decide every call. A repo
// session has no spec and sees every tool. The spec is pinned for the session,
// so the first successful read is kept; a failed read advertises everything for
// that listing or call (core still decides) and is retried on the next one.
//
// specFetchTimeout bounds the spec read behind tools/list.
const specFetchTimeout = 3 * time.Second

func grantFilter(fetch func(context.Context) (tools []string, definition bool, err error)) server.ToolFilterFunc {
	var mu sync.Mutex
	var granted map[string]bool // nil until a read succeeds
	var definition bool
	return func(ctx context.Context, all []mcp.Tool) []mcp.Tool {
		mu.Lock()
		defer mu.Unlock()
		if granted == nil {
			// Bounded: a gRPC call to an unreachable core waits for a connection
			// with no deadline, and tools/list must never hang the model's start.
			fctx, cancel := context.WithTimeout(ctx, specFetchTimeout)
			tools, def, err := fetch(fctx)
			cancel()
			if err != nil {
				slog.Warn("tools/list: spec unavailable, advertising every tool", "error", err)
				return all
			}
			definition, granted = def, map[string]bool{}
			for _, t := range tools {
				granted[t] = true
			}
		}
		if !definition {
			return all
		}
		out := make([]mcp.Tool, 0, len(granted))
		for _, t := range all {
			if granted[t.Name] {
				out = append(out, t)
			}
		}
		return out
	}
}
