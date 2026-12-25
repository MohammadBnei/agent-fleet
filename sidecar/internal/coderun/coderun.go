// Package coderun runs one Starlark script for the run_code tool (ADR-0090).
//
// The script runs in a child process: the sidecar re-executes itself with the
// hidden argument ChildArg, under an rlimit and with an empty environment. The
// child holds no credential and has no network path; every inner tool call and
// every llm_query is a request over a pipe that THIS process (the parent)
// carries out with the real handlers, grants and gateway key. The parent also
// enforces the call and llm budgets, and kills the child at the wall-time limit.
package coderun

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Limits per run (ADR-0090 §4, §3).
const (
	MaxSteps      = 5_000_000
	MaxWall       = 60 * time.Second
	MaxOutput     = 8 << 10
	MaxInnerCalls = 50
	MaxEffects    = 10 // inner calls to tools with an effect, inside MaxInnerCalls
	MaxLLMCalls   = 10
	MaxLLMInput   = 200 << 10 // bytes of prompt plus data JSON per llm_query
	MaxLLMTokens  = 20_000    // output tokens summed over llm_query calls in one run
	MaxMsg        = 4 << 20   // bytes of one pipe message, either way
	maxResult     = 6000      // bytes of the encoded result shown back
)

// Func is one inner tool. Call gets the script's kwargs as JSON-shaped values
// and returns the tool's text output.
type Func struct {
	Name   string
	Effect bool // counts against MaxEffects
	Call   func(ctx context.Context, args map[string]any) (string, error)
}

// Event is one inner call as the run really made it: End false when it starts, true when it has ended. Err and Text are
// the call's own outcome; the observer decides what of them to keep.
type Event struct {
	ID, Name string
	Args     map[string]any // the script's keywords, on the start event only
	End, Err bool
	Text     string
}

type observerKey struct{}

// WithObserver makes Run report every inner call and llm_query that actually runs, while the script runs: a call
// refused for its budget never started, so it is never reported.
func WithObserver(ctx context.Context, f func(Event)) context.Context {
	return context.WithValue(ctx, observerKey{}, f)
}

// observe returns the call's reporter: report(Event) for its start, then done(err, text). Both do nothing without an observer.
func observe(ctx context.Context, name string, args map[string]any) (done func(err error, text string)) {
	f, _ := ctx.Value(observerKey{}).(func(Event))
	if f == nil {
		return func(error, string) {}
	}
	var b [6]byte
	_, _ = rand.Read(b[:])
	id := "run_code-" + hex.EncodeToString(b[:])
	f(Event{ID: id, Name: name, Args: args})
	return func(err error, text string) { f(Event{ID: id, Name: name, End: true, Err: err != nil, Text: text}) }
}

// LLM is the route llm_query uses: the sidecar's loopback gateway (ADR-0088),
// which adds the key. Model is the sub-model.
type LLM struct {
	BaseURL string // e.g. http://127.0.0.1:9094
	Model   string
	KeyFile string
}

// Available reports whether the session holds a gateway key.
func (l *LLM) Available() bool {
	if l == nil || l.KeyFile == "" {
		return false
	}
	b, err := os.ReadFile(l.KeyFile)
	return err == nil && strings.TrimSpace(string(b)) != ""
}

// Run executes src in a child process and returns what goes back to the
// model. A nil or unavailable llm leaves llm_query undefined.
func Run(ctx context.Context, src string, funcs []Func, llm *LLM) (text string, isErr bool) {
	start := time.Now()
	text, outcome := run(ctx, src, funcs, llm, start)
	runs.inc(outcome)
	return text, outcome != "ok"
}

func run(ctx context.Context, src string, funcs []Func, llm *LLM, start time.Time) (string, string) {
	ctx, cancel := context.WithTimeout(ctx, MaxWall)
	defer cancel()
	// One child at a time per sidecar: caps do not multiply. A second run
	// waits for the first up to its own wall time.
	select {
	case slot <- struct{}{}:
		defer func() { <-slot }()
	case <-ctx.Done():
		return "error: busy: another run_code is still running in this session\n", "busy"
	}
	memCap, err := childCap(cgroupDir)
	if err != nil {
		return "error: " + err.Error() + "\n", "error"
	}
	exe, err := os.Executable()
	if err != nil {
		return "error: " + err.Error() + "\n", "error"
	}
	cmd := exec.CommandContext(ctx, exe, ChildArg, strconv.FormatInt(memCap, 10)) // SIGKILL at the wall-time limit
	cmd.Env = childEnv(memCap)
	cmd.WaitDelay = time.Second
	var stderr tail
	cmd.Stderr = &stderr
	in, _ := cmd.StdinPipe()
	outPipe, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		return "error: " + err.Error() + "\n", "error"
	}
	rd := bufio.NewReaderSize(outPipe, 64<<10)

	byName := map[string]Func{}
	names := make([]string, 0, len(funcs))
	for _, f := range funcs {
		byName[f.Name] = f
		names = append(names, f.Name)
	}
	var (
		inner, effects, llmCalls, llmToks int
		trace                             []string
		done                              msg
		finished                          bool
		fail                              string // why the parent gave up on the child
	)
	send := func(m msg) bool {
		if err := writeMsg(in, m); err != nil {
			fail = err.Error()
			return false
		}
		return true
	}
	if send(msg{T: "init", Src: src, Funcs: names, LLM: llm.Available()}) {
		for {
			var m msg
			if err := readMsg(rd, &m); err != nil {
				if errors.Is(err, errTooBig) {
					fail = fmt.Sprintf("the script's message exceeded the %d byte limit", MaxMsg)
				}
				break
			}
			if m.T == "done" {
				done, finished = m, true
				break
			}
			var reply msg
			switch m.T {
			case "call":
				reply = callTool(ctx, byName, m, &inner, &effects, &trace)
			case "llm":
				reply = callLLM(ctx, llm, m, &llmCalls, &llmToks, &trace)
			default:
				reply = msg{T: "reply", Err: "unknown request"}
			}
			if !send(reply) {
				break
			}
		}
	}
	_ = in.Close()
	if !finished {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()

	var b strings.Builder
	outcome := "ok"
	if finished {
		out := done.Out
		if lim := MaxOutput + maxResult + 256; len(out) > lim { // the child caps it; a child is not trusted to
			out = out[:lim] + "\n[output truncated]\n"
		}
		b.WriteString(out)
	}
	steps := done.Steps
	fmt.Fprintf(&b, "[run: %s, %d steps, %d inner calls, %d llm calls, %d llm tokens; calls: %s]\n",
		time.Since(start).Round(time.Millisecond), steps, inner, llmCalls, llmToks, strings.Join(trace, ", "))
	switch {
	case finished && done.Err == "":
	case finished:
		outcome = "error"
		b.WriteString("error: " + done.Err + "\n")
	case ctx.Err() != nil:
		outcome = "timeout"
		b.WriteString("error: wall-time limit\n")
	default:
		// The child ended without a verdict: killed by its rlimit or crashed.
		outcome = "memory"
		detail := fail
		if detail == "" {
			detail = fmt.Sprintf("child exited: %v; %s", waitErr, strings.TrimSpace(stderr.String()))
		}
		fmt.Fprintf(&b, "error: memory limit (the script was stopped by its %d MB cap): %.300s\n", memCap>>20, detail)
	}
	return b.String(), outcome
}

func callTool(ctx context.Context, byName map[string]Func, m msg, inner, effects *int, trace *[]string) msg {
	f, ok := byName[m.Name]
	if !ok {
		return msg{T: "reply", Err: "no such function"}
	}
	if *inner++; *inner > MaxInnerCalls {
		return msg{T: "reply", Err: fmt.Sprintf("inner call budget (%d) spent", MaxInnerCalls)}
	}
	if f.Effect {
		if *effects++; *effects > MaxEffects {
			return msg{T: "reply", Err: fmt.Sprintf("effect call budget (%d) spent: do the rest outside the script", MaxEffects)}
		}
	}
	*trace = append(*trace, f.Name)
	innerCalls.inc(f.Name)
	done := observe(ctx, f.Name, m.Args)
	text, err := f.Call(ctx, m.Args)
	done(err, text)
	if err != nil {
		return msg{T: "reply", Err: err.Error()}
	}
	if len(text) > MaxMsg/2 { // JSON escaping can double it
		return msg{T: "reply", Err: fmt.Sprintf("result is %d bytes, over the %d byte limit; narrow the call", len(text), MaxMsg/2)}
	}
	return msg{T: "reply", Text: text}
}

func callLLM(ctx context.Context, l *LLM, m msg, calls, toks *int, trace *[]string) msg {
	if !l.Available() {
		return msg{T: "reply", Err: "llm_query is not available"}
	}
	maxTok := max(m.Max, 1)
	if *calls >= MaxLLMCalls {
		return msg{T: "reply", Err: fmt.Sprintf("llm_query budget (%d calls) spent", MaxLLMCalls)}
	}
	if *toks+maxTok > MaxLLMTokens {
		return msg{T: "reply", Err: fmt.Sprintf("llm_query token budget (%d) spent", MaxLLMTokens)}
	}
	if len(m.Text) > MaxLLMInput {
		return msg{T: "reply", Err: fmt.Sprintf("llm_query: prompt plus data is %d bytes, over the %d byte limit; slice the data first", len(m.Text), MaxLLMInput)}
	}
	*calls++
	*trace = append(*trace, fmt.Sprintf("llm_query(%d chars)", len(m.Text)))
	done := observe(ctx, "llm_query", nil)
	reply := queryLLM(ctx, l, m, maxTok, toks)
	var err error
	if reply.Err != "" {
		err = errors.New(reply.Err)
	}
	done(err, reply.Text)
	return reply
}

func queryLLM(ctx context.Context, l *LLM, m msg, maxTok int, toks *int) msg {
	body, _ := json.Marshal(map[string]any{"model": l.Model, "max_tokens": maxTok,
		"messages": []any{map[string]any{"role": "user", "content": m.Text}}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(l.BaseURL, "/")+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return msg{T: "reply", Err: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return msg{T: "reply", Err: "llm_query: " + err.Error()}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode/100 != 2 {
		return msg{T: "reply", Err: fmt.Sprintf("llm_query: HTTP %d: %.200s", resp.StatusCode, raw)}
	}
	var out struct {
		Content []struct{ Type, Text string }
		Usage   struct {
			OutputTokens int `json:"output_tokens"`
		}
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return msg{T: "reply", Err: "llm_query: " + err.Error()}
	}
	*toks += out.Usage.OutputTokens
	llmTokens.add(out.Usage.OutputTokens)
	var sb strings.Builder
	for _, c := range out.Content {
		if c.Type == "text" {
			sb.WriteString(c.Text)
		}
	}
	text := sb.String()
	if len(text) > MaxMsg/2 {
		text = text[:MaxMsg/2]
	}
	return msg{T: "reply", Text: text}
}

// childEnv is all the child gets: no secrets, no gateway key, no proxy. The Go
// runtime settings keep its heap under the rlimit: GOMEMLIMIT is 60% of it.
func childEnv(memCap int64) []string {
	return []string{"GOMEMLIMIT=" + strconv.FormatInt(memCap*6/10, 10), "GOGC=50", "GOMAXPROCS=2"}
}

// slot serialises runs: one child at a time.
var slot = make(chan struct{}, 1)

// tail keeps the last 512 bytes written to it.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 512 {
		t.b = t.b[len(t.b)-512:]
	}
	return len(p), nil
}
func (t *tail) String() string { return string(t.b) }
