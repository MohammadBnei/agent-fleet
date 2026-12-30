package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
	"github.com/MohammadBnei/agent-fleet/sidecar/internal/coderun"
)

// Note writes one transcript row as the agent. WithNote sets it; without one run_code records nothing of its own.
type Note func(ctx context.Context, text string, t agentfleetv1.TranscriptEntryType)

// OpenNote is called once at the start of a script and returns the writer for that run: it is where the running
// turn's thread is taken, so every row of the run lands in the thread that called run_code, whatever turn runs by
// the time a row is written.
type OpenNote func(ctx context.Context) Note

// WithNote makes run_code record each sidecar-tool call and llm_query it really runs (docs/adr/0091 amendment
// 2026-12-25). A built-in (bash, read, ...) is not recorded here: the worker already writes its rows.
func WithNote(n OpenNote) Option { return func(o *options) { o.note = n } }

const (
	noteTimeout = 3 * time.Second // one record's write; a lost record is a log line
	drainWait   = 3 * time.Second // how long run_code waits for its rows before it returns
	// noteQueue is the most rows one run can make: a begin and an end for each inner call and each llm_query, so
	// the queue never fills and no row is dropped for being many.
	noteQueue = 2 * (coderun.MaxInnerCalls + coderun.MaxLLMCalls)
	maxField  = 128 // runes in a place or source string
	// maxRunLogBytes is the most log lines the records of one run_code hold in all: fifty reads of a log cannot write a
	// megabyte. A find past it keeps its counts and selector and says how many rows it left out.
	maxRunLogBytes = 60000
)

// place is where a call read, from its own arguments: never from anything the model says about itself. A nil place
// is a call with none, and the row says so.
type place map[string]any

// callRow and resultRow have the shape of the worker's toolCallRow and toolResultRow (worker/src/session.ts):
// the key order is part of the format.
type callRow struct {
	ID    string `json:"id"`
	Tool  string `json:"tool"`
	Input struct {
		Place place `json:"place"`
	} `json:"input"`
	Via string `json:"via"` // run_code for a call inside a script, direct for one the voice made itself
}

type resultRow struct {
	ToolUseID string `json:"toolUseId"`
	IsError   bool   `json:"isError"`
	Content   string `json:"content"` // JSON: {"state": found|empty|done|error, "source": ref, "facts": {...} on a find}
}

func capField(s string) string {
	if r := []rune(s); len(r) > maxField {
		return string(r[:maxField])
	}
	return s
}

// where is a call's place and the source a found result leads to, from its arguments alone. Only what the call
// really read counts; a tool with no place (metrics, send, llm_query) has none.
func where(tool string, a map[string]any) (place, string) {
	s := func(k string) string { v, _ := a[k].(string); return capField(v) }
	join := func(parts ...string) string {
		var out []string
		for _, p := range parts {
			if p != "" {
				out = append(out, p)
			}
		}
		return strings.Join(out, "/")
	}
	repo := s("repo")
	switch tool {
	case "forge_list":
		if repo != "" {
			return place{"repo": repo, "kind": s("kind")}, join("forge", repo, s("kind"))
		}
	case "forge_read":
		if n, ok := a["number"].(float64); ok && repo != "" {
			kind := map[string]string{"pulls": "pr", "issues": "issue"}[s("kind")]
			return place{"repo": repo, "kind": s("kind"), "number": int64(n)}, fmt.Sprintf("forge/%s/%s/%d", repo, kind, int64(n))
		}
	case "forge_ci":
		if repo != "" {
			return place{"repo": repo, "kind": s("kind")}, join("forge", repo, "ci", s("ref"))
		}
	case "query_metrics":
		if q := s("query"); q != "" {
			return place{"query": q}, "metrics/" + q
		}
	case "view_logs":
		// the voice's read by labels, or of what exists: its place is every name it gave
		if l, _ := a["labels"].(map[string]any); len(l) > 0 || s("list") != "" || (s("component") == "" && (s("namespace") != "" || s("app_name") != "")) {
			p := place{}
			for k, v := range l {
				if v, _ := v.(string); v != "" {
					p[capField(k)] = capField(v)
				}
			}
			for _, k := range []string{"namespace", "app_name", "job", "actions_task", "list"} {
				if v := s(k); v != "" {
					p[k] = v
				}
			}
			return p, join("logs", s("job"), s("namespace"), s("app_name"), s("list"))
		}
		if job := s("job"); job != "" {
			return place{"job": job, "actions_task": s("actions_task")}, join("logs", job, s("actions_task"))
		}
		if c := s("component"); c != "" {
			p := place{"component": c}
			if v := s("app_name"); v != "" {
				p["app"] = v
			}
			if v := s("namespace"); v != "" {
				p["namespace"] = v
			}
			return p, join("logs", c, s("app_name"))
		}
	}
	return nil, ""
}

// isEmpty is whether a call brought nothing back, judged on what each tool really returns: forge_list {"items":null},
// forge_read null, forge_ci {} (or null lists), view_logs "No logs found.", query_metrics a Prometheus answer with no
// series.
func isEmpty(tool, text string) bool {
	t := strings.TrimSpace(text)
	if t == "" || t == "No logs found." || (tool == "view_logs" && emptyLogs(t)) {
		return true
	}
	var v any
	if json.Unmarshal([]byte(t), &v) != nil {
		return false
	}
	if tool == "query_metrics" {
		if m, ok := v.(map[string]any); ok {
			if d, ok := m["data"].(map[string]any); ok { // a full Prometheus answer
				return nothing(d["result"])
			}
			if r, ok := m["result"]; ok { // core's QueryMetrics: the data envelope alone
				return nothing(r)
			}
		}
	}
	return nothing(v)
}

// emptyLogs: view_logs answers "No CI log lines for that sha ..." for a CI read with nothing, and a header with only
// "No logs found." under it for a log read with nothing: headers and that sentence, no log line.
func emptyLogs(t string) bool {
	if strings.HasPrefix(t, "No CI log lines") {
		return true
	}
	none := false
	for _, l := range strings.Split(t, "\n") {
		switch l = strings.TrimSpace(l); {
		case l == "":
		case l == "No logs found." || strings.HasPrefix(l, "No logs found"):
			none = true
		case strings.HasSuffix(l, ":"), strings.HasPrefix(l, "== ") && strings.HasSuffix(l, " =="): // a header, as core's "== CI task 7 =="
		default:
			return false
		}
	}
	return none
}

// nothing: null, an empty list or object, or an object whose every value is nothing.
func nothing(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case []any:
		return len(x) == 0
	case map[string]any:
		for _, e := range x {
			if !nothing(e) {
				return false
			}
		}
		return true
	}
	return false
}

// recorded are the calls that get rows here: not the built-ins, which the worker writes itself.
func recorded(name string) bool {
	for _, b := range builtins {
		if b.name == name {
			return false
		}
	}
	return true
}

const (
	viaRunCode = "run_code"
	viaDirect  = "direct"
)

// observer turns coderun's events into the two rows and writes them in order from one goroutine, so a slow or dead core
// never holds the script for more than drainWait. It keeps nothing of the prompt, the data or the output: only what,
// where, state and source. stop closes every call still open with an error row (a killed script leaves none open for
// ever) and waits up to drainWait for the rows to land, so they come before run_code's result, not after.
// lines says whether a log find may carry the log's lines: the voice's records only. A run as a whole holds at most
// maxRunLogBytes of them.
func (n Note) observer(via string, whole *wholeBox, lines bool) (observe func(coderun.Event), stop func()) {
	logLeft := maxRunLogBytes
	type began struct {
		place  place
		source string
		args   map[string]any
	}
	open := map[string]began{}
	rows := make(chan func(), noteQueue)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for w := range rows {
			w()
		}
	}()
	send := func(text string, t agentfleetv1.TranscriptEntryType) {
		select {
		case rows <- func() {
			ctx, cancel := context.WithTimeout(context.Background(), noteTimeout)
			defer cancel()
			defer func() { _ = recover() }()
			n(ctx, text, t)
		}:
		default:
			slog.Warn("run_code record dropped: the writer is behind")
		}
	}
	result := func(id, state, src string, facts map[string]any) {
		content, _ := json.Marshal(struct {
			State  string         `json:"state"`
			Source string         `json:"source"`
			Facts  map[string]any `json:"facts,omitempty"`
		}{state, src, facts})
		out, _ := json.Marshal(resultRow{ToolUseID: id, IsError: state == "error", Content: string(content)})
		send(string(out), agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_USER)
	}
	observe = func(e coderun.Event) {
		if !recorded(e.Name) {
			return
		}
		if !e.End {
			p, src := where(e.Name, e.Args)
			open[e.ID] = began{p, src, e.Args}
			var r callRow
			r.ID, r.Tool, r.Input.Place, r.Via = e.ID, e.Name, p, via
			b, _ := json.Marshal(r)
			send(string(b), agentfleetv1.TranscriptEntryType_TRANSCRIPT_ENTRY_TYPE_ASSISTANT)
			return
		}
		b := open[e.ID]
		delete(open, e.ID)
		if w := whole.take(); w != "" && !e.Err {
			e.Text = w // the call's whole-line answer: a find keeps what the model's answer cut
		}
		// found needs a source: a call that read nothing it can point to is done, never a find.
		state, src := "done", ""
		var facts map[string]any
		switch {
		case e.Err:
			state = "error"
		case isEmpty(e.Name, e.Text):
			state = "empty"
		case b.source != "":
			state, src = "found", b.source
			allow := 0
			if lines {
				allow = min(maxLogBytes, logLeft)
			}
			facts = factsOf(e.Name, e.Text, b.args, allow)
			if ls, ok := facts["lines"].([]string); ok {
				for _, l := range ls {
					logLeft -= len(l)
				}
			}
		}
		result(e.ID, state, src, facts)
	}
	stop = func() {
		for id := range open { // the script ended or was killed inside these
			result(id, "error", "", nil)
		}
		close(rows)
		select {
		case <-finished:
		case <-time.After(drainWait): // the writer goes on in the background, in order
		}
	}
	return observe, stop
}
