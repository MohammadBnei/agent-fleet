// Package localapi is the sidecar's second local surface — a plain
// localhost HTTP/JSON API (deliberately not MCP-shaped, not gRPC) for the
// TS worker wrapper's own control-flow and housekeeping calls: everything
// worker/src/session.ts/db.ts/index.ts used to do via direct SQL, plus —
// the load-bearing one — delivering live human messages for streamInput()
// (docs/adr/0020 point 5's third responsibility, docs/adr/0021 point 2).
// None of this is something the agent decides to do; it's the wrapper's
// own event-driven orchestration, kept on a separate surface from the
// agent-facing MCP server above even though both funnel through the same
// coreclient.Client underneath. Plain HTTP/JSON, not gRPC, so the worker
// doesn't need a gRPC client library dependency for a single local,
// low-volume, request-response API — Bun's native fetch() is enough.
package localapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"

	"github.com/MohammadBnei/agent-fleet/sidecar/internal/coderun"
	"github.com/MohammadBnei/agent-fleet/sidecar/internal/coreclient"
)

// sseKeepAliveInterval is how often humanMessagesHandler writes a comment
// line while idle. Confirmed live in prod: with no keep-alive, this feed
// can go silent at the wire level for as long as there's simply no new
// human message (core's own poll loop never touches the wire when it
// finds nothing new) — long enough for something upstream to eventually
// kill the connection outright (a redeploy, an idle-connection reaper,
// ...), which then permanently ends this task's ability to ever receive
// another human message (see streamHumanMessages' own reconnect loop on
// the worker side for the other half of this fix). 15s is comfortably
// under any idle-connection policy this is realistically up against.
const sseKeepAliveInterval = 15 * time.Second

func New(core *coreclient.Client) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /journal", journalHandler(core))
	mux.HandleFunc("POST /session-id", sessionIDHandler(core))
	mux.HandleFunc("POST /turn", turnHandler(core))
	mux.HandleFunc("POST /telemetry", telemetryHandler(core))
	mux.HandleFunc("POST /message", messageHandler(core))
	mux.HandleFunc("GET /human-messages", humanMessagesHandler(core))
	mux.HandleFunc("GET /task", taskHandler(core))
	mux.HandleFunc("POST /permission-mode", permissionModeHandler(core))
	mux.HandleFunc("POST /grant/consume", grantConsumeHandler(core))
	mux.HandleFunc("POST /spans", spansHandler(core))
	mux.HandleFunc("GET /script-calls", scriptCallsHandler(coderun.Worker))
	mux.HandleFunc("POST /script-calls/{id}", scriptAnswerHandler(coderun.Worker))
	return mux
}

// scriptPollWait is how long GET /script-calls holds a poll open with nothing to hand out.
var scriptPollWait = 25 * time.Second

// scriptCallsHandler hands the worker the next built-in call a run_code
// script made (ADR-0090 §2b): 200 with the call, or 204 when none came within
// scriptPollWait. The worker decides and runs it, then posts the answer.
func scriptCallsHandler(r *coderun.Relay) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		ctx, cancel := context.WithTimeout(req.Context(), scriptPollWait)
		defer cancel()
		c, ok := r.Next(ctx)
		if !ok {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, http.StatusOK, c)
	}
}

func scriptAnswerHandler(r *coderun.Relay) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		var a coderun.Answer
		if err := decodeJSON(req, &a); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if !r.Resolve(req.PathValue("id"), a) {
			writeError(w, http.StatusNotFound, errors.New("no script waits for this call"))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// NewHealth is the sidecar's only listener that binds beyond loopback, and it
// serves exactly one route. kubelet dials a StartupProbe at the POD IP, so
// /readyz cannot sit on the mux above once that one is bound to 127.0.0.1 —
// the probe would fail its whole budget while the sidecar was fine.
//
// Keep it that way: every other route here acts under the session's authority,
// and this one only answers "is core reachable yet", which is not worth
// authenticating and not worth leaking anything else to reach.
func NewHealth(core *coreclient.Client) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", readyzHandler(core))
	// Code-mode counters (ADR-0090 §4), Prometheus text format.
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		coderun.WriteMetrics(w)
	})
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func decodeJSON(r *http.Request, v any) error {
	defer func() { _ = r.Body.Close() }()
	return json.NewDecoder(r.Body).Decode(v)
}

// readyzHandler backs the provisioner's StartupProbe on the sidecar init
// container — 200 only once core.WaitReady (started in main) has observed a
// live connection to core, 503 until then. Deliberately not the same as
// "process is up": a bare TCP/liveness check passes immediately regardless
// of whether core is reachable, which is what let the worker container
// start against an unreachable core in the first place.
func readyzHandler(core *coreclient.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !core.Ready() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
}

// heartbeatHandler and statusHandler used to live here, backing POST
// /heartbeat and POST /status. Both are deleted in docs/adr/0048 along with
// the RPCs behind them: liveness reconciles against Kubernetes instead of a
// 30s timer inside the worker, and a polymorphic session has no completion
// the worker is in a position to report.

func journalHandler(core *coreclient.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Repo      string `json:"repo"`
			Actor     string `json:"actor"`
			EventType string `json:"eventType"`
			Payload   any    `json:"payload"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		payloadJSON, err := json.Marshal(body.Payload)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if err := core.AppendJournal(r.Context(), body.Repo, body.Actor, body.EventType, string(payloadJSON)); err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

// turnHandler is how the worker names the thread and entry its one running turn answers (docs/adr/0084 §4): from
// then on every call this sidecar makes to core carries the thread, and every effect method a key of
// (session, thread, entry seq, call ordinal). An empty thread ends the turn.
func turnHandler(core *coreclient.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Thread string `json:"thread"`
			Seq    int64  `json:"seq"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		core.SetTurn(body.Thread, body.Seq)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

func sessionIDHandler(core *coreclient.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			SessionID string `json:"sessionId"`
			Model     string `json:"model"`
			// The thread this SDK session id belongs to (docs/adr/0084 §4); "" is main.
			ThreadKey string `json:"threadKey"`
			// No leaseId: the sidecar sends its own lease, so core can still
			// reject the write if this pod was replaced (docs/adr/0041), and
			// the worker holds no copy (docs/adr/0064). An older worker's
			// leaseId (sent through 6.24) is an unknown key, ignored.
		}
		if err := decodeJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if err := core.SaveSessionID(r.Context(), body.SessionID, body.Model, body.ThreadKey); err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

// stillHoldsLeaseHandler is gone with the reclaim whose race it guarded.

func telemetryHandler(core *coreclient.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var summary any
		if err := decodeJSON(r, &summary); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		summaryJSON, err := json.Marshal(summary)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		// Wanted diff paths are dropped here on purpose: this endpoint is the
		// wrapper posting an arbitrary summary, and it is the telemetry loop —
		// the thing that actually has a worktree and a schedule — that answers
		// them. Nothing in worker/src calls this today.
		if _, err := core.PushToolTelemetry(r.Context(), string(summaryJSON), ""); err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

// messageHandler lets the wrapper itself post into the transcript — the
// round-cap checkpoint text and the agent's raw assistant narration (today
// relayed directly to Discord by worker/src/discord.ts, now gone; both
// route through core's existing relay loop instead, so Discord delivery
// stays uniform whether a message came from the agent's own send_message
// tool call or the wrapper's own housekeeping). Not agent-initiated, so it
// lives here rather than the MCP server, even though it ends up as the
// exact same kind of transcript entry.
func messageHandler(core *coreclient.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			From string `json:"from"`
			Text string `json:"text"`
			Type string `json:"type"`
			// Correlates this entry to an earlier one, the same
			// reply_to_seq the dashboard's own permission_response and
			// answer entries carry. The wrapper needs it to record a
			// permission it resolved on the human's behalf — without it,
			// that resolution existed only in the worker's memory and every
			// dashboard surface went on showing the request as pending.
			ReplyTo int64 `json:"replyTo"`
			// Core dedups an append on this key (docs/adr/0070 §3); empty
			// means never deduplicated.
			IdempotencyKey string `json:"idempotencyKey"`
			// The thread of a standing character's turn that wrote this (docs/adr/0084 §4), when it is not the
			// turn running now. Empty files it under the running turn's.
			ThreadKey string `json:"threadKey"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if body.From == "" || body.Text == "" {
			writeError(w, http.StatusBadRequest, errors.New("from and text are required"))
			return
		}
		// The local API has no auth, so any process in the pod reaches it. The
		// only key a caller may choose is its own session's result key; core's
		// other keys (dispatch, stale-decision) must stay out of reach.
		if body.IdempotencyKey != "" && !strings.HasPrefix(body.IdempotencyKey, "result:"+core.TaskID()+":") {
			writeError(w, http.StatusBadRequest, errors.New("idempotencyKey must be a result key of this session"))
			return
		}
		var seq int64
		var err error
		ctx := coreclient.WithThread(r.Context(), body.ThreadKey)
		if body.ReplyTo > 0 {
			seq, err = core.AppendReplyMessage(ctx, body.From, body.Text, stringToProtoType(body.Type), body.IdempotencyKey, body.ReplyTo)
		} else {
			seq, err = core.SendMessage(ctx, body.From, body.Text, stringToProtoType(body.Type), body.IdempotencyKey)
		}
		if err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]int64{"seq": seq})
	}
}

// humanMessagesHandler is Server-Sent Events, not a gRPC stream — the
// worker consumes it with a plain fetch()+ReadableStream, no new
// client-library dependency needed for the one local streaming call it
// makes (docs/adr/0021 point 2). sinceSeq comes from the query string —
// the worker's own reconnect loop passes the last seq it actually
// processed so a reconnect resumes exactly where it left off instead of
// replaying (or worse, silently missing) history. It runs
// core.StreamHumanMessages in its own goroutine so a keep-alive ticker
// can still write to the response while that call is blocked waiting on
// the next real message.
func humanMessagesHandler(core *coreclient.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sinceSeq := int64(0)
		if v := r.URL.Query().Get("sinceSeq"); v != "" {
			if parsed, err := strconv.ParseInt(v, 10, 64); err == nil {
				sinceSeq = parsed
			}
		}
		// The spec sha the worker applied (docs/adr/0066 §8), kept for the
		// agent's wait_for_messages too: see coreclient.Client.specSHA.
		core.SetAgentSpecSHA(r.URL.Query().Get("agentSpecSha"))
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeError(w, http.StatusInternalServerError, errors.New("response writer does not support flushing"))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)

		// core.StreamHumanMessages only ever writes when onEntry fires, so
		// without this ticker the connection can go byte-silent for as long
		// as there's simply nothing new to deliver.
		var writeMu sync.Mutex
		write := func(b []byte) {
			writeMu.Lock()
			defer writeMu.Unlock()
			_, _ = w.Write(b)
			flusher.Flush()
		}

		done := make(chan error, 1)
		go func() {
			done <- core.StreamHumanMessages(r.Context(), sinceSeq, func(entry *agentfleetv1.TranscriptEntry) {
				payload, _ := json.Marshal(map[string]any{
					"seq": entry.GetSeq(), "from": entry.GetFrom(), "text": entry.GetText(), "type": protoTypeToString(entry.GetType()),
					"replyTo": entry.ReplyTo, "authorName": entry.GetAuthorName(), "threadKey": entry.GetThreadKey(),
				})
				write([]byte("data: " + string(payload) + "\n\n"))
			})
		}()

		ticker := time.NewTicker(sseKeepAliveInterval)
		defer ticker.Stop()
		for {
			select {
			case err := <-done:
				if err != nil {
					slog.Info("human-messages stream ended", "error", err)
				}
				return
			case <-ticker.C:
				write([]byte(": keep-alive\n\n"))
			case <-r.Context().Done():
				return
			}
		}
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
	case "tool_call":
		return agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_TOOL_CALL
	case "system":
		return agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_SYSTEM
	case "assistant":
		return agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_ASSISTANT
	case "user":
		return agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_USER
	case "result":
		return agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_RESULT
	case "permission_mode":
		return agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_PERMISSION_MODE
	case "permission_request":
		return agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_PERMISSION_REQUEST
	case "permission_response":
		return agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_PERMISSION_RESPONSE
	case "interrupt":
		return agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_INTERRUPT
	case "card":
		// Only core writes a card (SendMessage refuses it); the case is here so
		// the read path's string round-trips.
		return agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_CARD
	case "model_switch":
		return agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_MODEL_SWITCH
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
	case agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_TOOL_CALL:
		return "tool_call"
	case agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_SYSTEM:
		return "system"
	case agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_ASSISTANT:
		return "assistant"
	case agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_USER:
		return "user"
	case agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_RESULT:
		return "result"
	case agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_PERMISSION_MODE:
		return "permission_mode"
	case agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_PERMISSION_REQUEST:
		return "permission_request"
	case agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_PERMISSION_RESPONSE:
		return "permission_response"
	case agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_INTERRUPT:
		return "interrupt"
	case agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_CARD:
		return "card"
	case agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_MODEL_SWITCH:
		return "model_switch"
	default:
		return ""
	}
}

// taskHandler serves the worker its own session row at startup.
//
// It exists for one reason that matters: permission_mode must be RESTORED on
// a warm, or every resume of a session a human put into acceptEdits/plan/auto
// silently reverts to "default".
//
// This handler previously returned `guidance: ""` and `baseBranch: "main"`
// hardcoded — so the operator's chosen prompt snippets, resolved and stored
// at task-creation time, never once reached the model, and every repo's base
// branch was reported as main regardless of its actual configuration. Both
// fields are gone with their columns (docs/adr/0048), and the agent reads
// its own branch from git.
func taskHandler(core *coreclient.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		resp, err := core.GetTask(r.Context())
		if err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
		session := resp.GetSession()
		// description is a label, not an instruction — the session's actual
		// instruction is its first transcript entry.
		response := map[string]any{"description": session.GetDescription()}
		if session.PermissionMode != nil {
			response["permissionMode"] = *session.PermissionMode
		}
		if session.Model != nil {
			response["model"] = *session.Model
		}
		if session.Effort != nil {
			response["effort"] = *session.Effort
		}
		if session.ContextTokens != nil {
			response["contextTokens"] = *session.ContextTokens
		}
		// How long the gate waits on a decision (docs/adr/0082 §5); 0 is
		// the worker's own default.
		response["decisionWaitMs"] = resp.GetDecisionWaitMs()
		// A standing character's other threads' SDK session ids (docs/adr/0084 §4); main resumes from the
		// worker's own RESUME_SESSION_ID.
		if ids := resp.GetThreadSessionIds(); len(ids) > 0 {
			response["threadSessionIds"] = ids
		}
		// The house and itself of a session that does no coding job (docs/adr/0091 amendment 2026-12-25); absent for any
		// other session and from an older core.
		if h := resp.GetHouse(); h != "" {
			response["house"] = h
		}
		// For the commit hook's Agent-Definition trailer (worker/git-hooks).
		if session.DefinitionSha != nil {
			response["definitionSha"] = *session.DefinitionSha
		}
		// A role session's spec (docs/adr/0067 §4), as protojson so the
		// worker reads the proto's own camelCase names, every field present.
		if spec := resp.GetAgentSpec(); spec != nil {
			b, err := protojson.MarshalOptions{EmitUnpopulated: true}.Marshal(spec)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err)
				return
			}
			response["agentSpec"] = json.RawMessage(b)
			response["agentSpecSha"] = resp.GetAgentSpecSha()
			response["grants"] = resp.GetGrants()
		}
		writeJSON(w, http.StatusOK, response)
	}
}

// permissionModeHandler persists the current permission mode to the database.
// Used by the worker to save the initial "default" mode or when the mode
// changes.
func permissionModeHandler(core *coreclient.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Mode string `json:"mode"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if body.Mode == "" {
			writeError(w, http.StatusBadRequest, errors.New("mode is required"))
			return
		}
		if err := core.SetPermissionMode(r.Context(), body.Mode); err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

// grantConsumeHandler spends a one-time grant for {tool, input}
// (docs/adr/0082 §5): {"granted", "decisionId"}. The session is the
// sidecar's own; the body cannot name another. Any core error is a 502:
// the worker reads every failure as not granted.
func grantConsumeHandler(core *coreclient.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Tool  string          `json:"tool"`
			Input json.RawMessage `json:"input"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if body.Tool == "" || len(body.Input) == 0 {
			writeError(w, http.StatusBadRequest, errors.New("tool and input are required"))
			return
		}
		res, err := core.ConsumeGrant(r.Context(), body.Tool, string(body.Input))
		if err != nil {
			writeError(w, http.StatusBadGateway, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"granted": res.GetGranted(), "decisionId": res.GetDecisionId()})
	}
}
