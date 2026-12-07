// Package coderun runs one Starlark script for the run_code tool (ADR-0090).
// The interpreter is a library: no files, no load(), no network of its own.
// A script reaches the world only through the Funcs it is handed and llm_query.
package coderun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

// Limits per run (ADR-0090 §4, §3).
const (
	MaxSteps      = 5_000_000
	MaxWall       = 60 * time.Second
	MaxOutput     = 8 << 10
	MaxInnerCalls = 50
	MaxLLMCalls   = 10
	MaxLLMInput   = 200 << 10 // bytes of prompt plus data JSON per llm_query
	MaxHeap       = 128 << 20 // live heap, process-wide, before every run is cancelled (sidecar limit: 512Mi, 256Mi Guaranteed)
	MaxLLMTokens  = 20_000    // output tokens summed over llm_query calls in one run
	maxResult     = 6000      // bytes of the encoded result shown back
)

// Func is one inner tool. Call gets the script's kwargs as JSON-shaped values
// and returns the tool's text output.
type Func struct {
	Name string
	Call func(ctx context.Context, args map[string]any) (string, error)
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

type run struct {
	out       bytes.Buffer
	inner     int
	llmCalls  int
	llmTokens int
	trace     []string
}

// Run executes src and returns what goes back to the model. A nil or
// unavailable llm leaves llm_query undefined.
func Run(ctx context.Context, src string, funcs []Func, llm *LLM) (text string, isErr bool) {
	r := &run{}
	ctx, cancel := context.WithTimeout(ctx, MaxWall)
	defer cancel()
	th := &starlark.Thread{Name: "run_code", Print: func(_ *starlark.Thread, msg string) { r.write(msg + "\n") }}
	th.SetMaxExecutionSteps(MaxSteps)
	defer watch(th)()
	go func() { <-ctx.Done(); th.Cancel("wall-time limit") }()

	env := starlark.StringDict{"json_encode": starlark.NewBuiltin("json_encode", jsonEncode)}
	for _, f := range funcs {
		env[f.Name] = r.innerBuiltin(ctx, f)
	}
	if llm.Available() {
		env["llm_query"] = r.llmBuiltin(ctx, llm)
	}

	start := time.Now()
	opts := &syntax.FileOptions{While: true, TopLevelControl: true, Set: true, GlobalReassign: true, Recursion: true}
	for k, v := range guardBuiltins() {
		env[k] = v
	}
	var globals starlark.StringDict
	f, err := opts.Parse("run_code.star", src, 0)
	if err == nil {
		err = guardFile(f)
	}
	if err == nil {
		var prog *starlark.Program
		if prog, err = starlark.FileProgram(f, env.Has); err == nil {
			globals, err = prog.Init(th, env)
		}
	}

	var b strings.Builder
	b.WriteString(r.out.String())
	if res, ok := globals["result"]; ok {
		jv, jerr := toJSON(res)
		j, _ := json.Marshal(jv)
		if jerr != nil {
			err = errors.Join(err, fmt.Errorf("result: %w", jerr))
			j = nil
		}
		if len(j) > maxResult {
			j = append(j[:maxResult:maxResult], "...[truncated]"...)
		}
		fmt.Fprintf(&b, "result = %s\n", j)
	}
	fmt.Fprintf(&b, "[run: %s, %d steps, %d inner calls, %d llm calls, %d llm tokens; calls: %s]\n",
		time.Since(start).Round(time.Millisecond), th.ExecutionSteps(), r.inner, r.llmCalls, r.llmTokens, strings.Join(r.trace, ", "))
	outcome := "ok"
	if err != nil {
		outcome = "error"
		var ee *starlark.EvalError
		if errors.As(err, &ee) {
			fmt.Fprintf(&b, "error: %s\n", ee.Backtrace())
		} else {
			fmt.Fprintf(&b, "error: %v\n", err)
		}
		if ctx.Err() != nil {
			outcome = "timeout"
		} else if strings.Contains(err.Error(), "memory limit") {
			outcome = "memory"
		}
	}
	runs.inc(outcome)
	return b.String(), err != nil
}

// One watchdog serves the whole sidecar while any run is active: if the live
// heap passes MaxHeap it cancels every active run with "memory limit". Starlark
// has no allocation hook, so this polls; it is the second line behind the
// per-operation cap in guard.go, and the container limit is the last.
var (
	wdMu     sync.Mutex
	wdActive = map[*starlark.Thread]struct{}{}
)

// watch registers th and returns its unregister.
func watch(th *starlark.Thread) (done func()) {
	wdMu.Lock()
	defer wdMu.Unlock()
	wdActive[th] = struct{}{}
	if len(wdActive) == 1 {
		go watchdog()
	}
	return func() {
		wdMu.Lock()
		defer wdMu.Unlock()
		delete(wdActive, th)
	}
}

func watchdog() {
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for range tick.C {
		wdMu.Lock()
		if len(wdActive) == 0 {
			wdMu.Unlock()
			return
		}
		wdMu.Unlock()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		if ms.HeapAlloc <= MaxHeap {
			continue
		}
		runtime.GC() // HeapAlloc counts garbage not yet swept
		runtime.ReadMemStats(&ms)
		if ms.HeapAlloc <= MaxHeap {
			continue
		}
		wdMu.Lock()
		for th := range wdActive {
			th.Cancel("memory limit")
		}
		wdMu.Unlock()
	}
}

// write appends one print, capped per write so a single huge print cannot
// overshoot the output budget.
func (r *run) write(s string) {
	room := MaxOutput - r.out.Len()
	if room <= 0 {
		return
	}
	if len(s) > room {
		s = s[:room-1] + "\n"
		r.out.WriteString(s)
		r.out.WriteString("[output truncated]\n")
		return
	}
	r.out.WriteString(s)
}

func (r *run) innerBuiltin(ctx context.Context, f Func) *starlark.Builtin {
	return starlark.NewBuiltin(f.Name, func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kw []starlark.Tuple) (starlark.Value, error) {
		if len(args) > 0 {
			return nil, fmt.Errorf("%s: keyword arguments only", f.Name)
		}
		if r.inner++; r.inner > MaxInnerCalls {
			return nil, fmt.Errorf("inner call budget (%d) spent", MaxInnerCalls)
		}
		m := map[string]any{}
		for _, kv := range kw {
			jv, err := toJSON(kv[1])
			if err != nil {
				return nil, fmt.Errorf("%s: %w", f.Name, err)
			}
			m[string(kv[0].(starlark.String))] = jv
		}
		r.trace = append(r.trace, f.Name)
		innerCalls.inc(f.Name)
		text, err := f.Call(ctx, m)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f.Name, err)
		}
		dec := json.NewDecoder(strings.NewReader(text))
		dec.UseNumber()
		var v any
		if dec.Decode(&v) == nil && !dec.More() {
			return toStar(v), nil
		}
		return starlark.String(text), nil
	})
}

func (r *run) llmBuiltin(ctx context.Context, l *LLM) *starlark.Builtin {
	return starlark.NewBuiltin("llm_query", func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kw []starlark.Tuple) (starlark.Value, error) {
		var prompt string
		var data starlark.Value = starlark.None
		maxTok := 800
		if err := starlark.UnpackArgs("llm_query", args, kw, "prompt", &prompt, "data?", &data, "max_tokens?", &maxTok); err != nil {
			return nil, err
		}
		if maxTok < 1 {
			maxTok = 1
		}
		if r.llmCalls >= MaxLLMCalls {
			return nil, fmt.Errorf("llm_query budget (%d calls) spent", MaxLLMCalls)
		}
		if r.llmTokens+maxTok > MaxLLMTokens {
			return nil, fmt.Errorf("llm_query token budget (%d) spent", MaxLLMTokens)
		}
		content := prompt
		if data != starlark.None {
			jv, err := toJSON(data)
			if err != nil {
				return nil, fmt.Errorf("llm_query: data: %w", err)
			}
			j, _ := json.Marshal(jv)
			content += "\n\n<data>\n" + string(j) + "\n</data>"
		}
		if len(content) > MaxLLMInput {
			return nil, fmt.Errorf("llm_query: prompt plus data is %d bytes, over the %d byte limit; slice the data first", len(content), MaxLLMInput)
		}
		r.llmCalls++
		r.trace = append(r.trace, fmt.Sprintf("llm_query(%d chars)", len(content)))
		body, _ := json.Marshal(map[string]any{"model": l.Model, "max_tokens": maxTok,
			"messages": []any{map[string]any{"role": "user", "content": content}}})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(l.BaseURL, "/")+"/v1/messages", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("anthropic-version", "2023-06-01")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("llm_query: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if resp.StatusCode/100 != 2 {
			return nil, fmt.Errorf("llm_query: HTTP %d: %.200s", resp.StatusCode, raw)
		}
		var out struct {
			Content []struct{ Type, Text string }
			Usage   struct {
				OutputTokens int `json:"output_tokens"`
			}
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, fmt.Errorf("llm_query: %w", err)
		}
		r.llmTokens += out.Usage.OutputTokens
		llmTokens.add(out.Usage.OutputTokens)
		var sb strings.Builder
		for _, c := range out.Content {
			if c.Type == "text" {
				sb.WriteString(c.Text)
			}
		}
		return starlark.String(sb.String()), nil
	})
}

func jsonEncode(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, _ []starlark.Tuple) (starlark.Value, error) {
	if len(args) != 1 {
		return nil, errors.New("json_encode takes one value")
	}
	jv, err := toJSON(args[0])
	if err != nil {
		return nil, fmt.Errorf("json_encode: %w", err)
	}
	b, _ := json.Marshal(jv)
	return starlark.String(b), nil
}

// toStar converts decoded JSON into Starlark values.
func toStar(v any) starlark.Value {
	switch x := v.(type) {
	case nil:
		return starlark.None
	case bool:
		return starlark.Bool(x)
	case json.Number:
		if i, ok := new(big.Int).SetString(x.String(), 10); ok {
			return starlark.MakeBigInt(i)
		}
		f, _ := x.Float64()
		return starlark.Float(f)
	case float64:
		if x == float64(int64(x)) {
			return starlark.MakeInt64(int64(x))
		}
		return starlark.Float(x)
	case string:
		return starlark.String(x)
	case []any:
		l := make([]starlark.Value, len(x))
		for i, e := range x {
			l[i] = toStar(e)
		}
		return starlark.NewList(l)
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		d := starlark.NewDict(len(x))
		for _, k := range keys {
			_ = d.SetKey(starlark.String(k), toStar(x[k]))
		}
		return d
	}
	return starlark.String(fmt.Sprint(v))
}

// maxDepth bounds toJSON's recursion; a cycle is refused by name before it.
const maxDepth = 100

// toJSON converts a Starlark value to JSON-shaped Go values. A cyclic or
// too deeply nested value is an error: an unguarded recursion would be a Go
// stack overflow, which kills the whole sidecar.
func toJSON(v starlark.Value) (any, error) {
	return (&encoder{seen: map[starlark.Value]bool{}}).enc(v, 0)
}

type encoder struct{ seen map[starlark.Value]bool } // containers on the current path

func (e *encoder) enc(v starlark.Value, depth int) (any, error) {
	if depth > maxDepth {
		return nil, fmt.Errorf("value nested deeper than %d", maxDepth)
	}
	switch x := v.(type) {
	case starlark.NoneType:
		return nil, nil
	case starlark.Bool:
		return bool(x), nil
	case starlark.Int:
		if i, ok := x.Int64(); ok {
			return i, nil
		}
		return x.String(), nil
	case starlark.Float:
		return float64(x), nil
	case starlark.String:
		return string(x), nil
	case *starlark.List, *starlark.Dict:
		if e.seen[v] {
			return nil, errors.New("cyclic value cannot be encoded")
		}
		e.seen[v] = true
		defer delete(e.seen, v)
		if l, ok := x.(*starlark.List); ok {
			out := make([]any, l.Len())
			for i := range out {
				var err error
				if out[i], err = e.enc(l.Index(i), depth+1); err != nil {
					return nil, err
				}
			}
			return out, nil
		}
		m := map[string]any{}
		for _, kv := range x.(*starlark.Dict).Items() {
			k, ok := starlark.AsString(kv[0])
			if !ok {
				k = kv[0].String()
			}
			var err error
			if m[k], err = e.enc(kv[1], depth+1); err != nil {
				return nil, err
			}
		}
		return m, nil
	case starlark.Tuple:
		out := make([]any, len(x))
		for i, el := range x {
			var err error
			if out[i], err = e.enc(el, depth+1); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return v.String(), nil
}
