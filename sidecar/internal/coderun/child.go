package coderun

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

// MaybeChild runs the child and exits when the process was started as one.
// The sidecar's main and the test binaries call it first.
func MaybeChild() {
	if len(os.Args) > 1 && os.Args[1] == ChildArg {
		childMain()
		os.Exit(0)
	}
}

// childMain: set the rlimit before anything allocates, read the one init
// message, run the script, send the verdict. stdout is the protocol; nothing
// else may write to it.
func childMain() {
	memCap := int64(DefaultChildCap)
	if len(os.Args) > 2 {
		if n, err := strconv.ParseInt(os.Args[2], 10, 64); err == nil && n > 0 {
			memCap = n
		}
	}
	limitMemory(memCap)
	rd := bufio.NewReaderSize(os.Stdin, 64<<10)
	var init msg
	if err := readMsg(rd, &init); err != nil || init.T != "init" {
		os.Exit(3)
	}
	c := &child{rd: rd, out: os.Stdout}
	done := c.run(init)
	if err := writeMsg(c.out, done); err != nil { // the verdict itself is too big: say so, small
		_ = writeMsg(c.out, msg{T: "done", Err: err.Error()})
	}
}

type child struct {
	rd  *bufio.Reader
	out *os.File
	buf bytes.Buffer // printed output
}

// ask sends one request to the parent and waits for its reply.
func (c *child) ask(m msg) (string, error) {
	if err := writeMsg(c.out, m); err != nil {
		return "", err
	}
	var r msg
	if err := readMsg(c.rd, &r); err != nil {
		return "", fmt.Errorf("parent: %w", err)
	}
	if r.Err != "" {
		return "", errors.New(r.Err)
	}
	return r.Text, nil
}

func (c *child) write(s string) {
	room := MaxOutput - c.buf.Len()
	if room <= 0 {
		return
	}
	if len(s) > room {
		c.buf.WriteString(s[:room-1] + "\n[output truncated]\n")
		return
	}
	c.buf.WriteString(s)
}

func (c *child) run(init msg) msg {
	th := &starlark.Thread{Name: "run_code", Print: func(_ *starlark.Thread, s string) { c.write(s + "\n") }}
	th.SetMaxExecutionSteps(MaxSteps)

	env := starlark.StringDict{"json_encode": starlark.NewBuiltin("json_encode", jsonEncode)}
	for _, name := range init.Funcs {
		env[name] = c.toolBuiltin(name)
	}
	if init.LLM {
		env["llm_query"] = c.llmBuiltin()
	}
	for k, v := range guardBuiltins() {
		env[k] = v
	}
	// help() lists what this run can call (Starlark's dir() needs an argument).
	names := []string{"json_encode"}
	names = append(names, init.Funcs...)
	if init.LLM {
		names = append(names, "llm_query")
	}
	sort.Strings(names)
	env["help"] = starlark.NewBuiltin("help", func(_ *starlark.Thread, _ *starlark.Builtin, _ starlark.Tuple, _ []starlark.Tuple) (starlark.Value, error) {
		vals := make([]starlark.Value, len(names))
		for i, n := range names {
			vals[i] = starlark.String(n)
		}
		return starlark.NewList(vals), nil
	})

	opts := &syntax.FileOptions{While: true, TopLevelControl: true, Set: true, GlobalReassign: true, Recursion: true}
	var globals starlark.StringDict
	f, err := opts.Parse("run_code.star", init.Src, 0)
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
	b.WriteString(c.buf.String())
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
	done := msg{T: "done", Out: b.String(), Steps: th.ExecutionSteps()}
	if err != nil {
		var ee *starlark.EvalError
		if errors.As(err, &ee) {
			done.Err = ee.Backtrace()
		} else {
			done.Err = err.Error()
		}
		if len(done.Err) > 4096 {
			done.Err = done.Err[:4096] + "...[truncated]"
		}
	}
	return done
}

func (c *child) toolBuiltin(name string) *starlark.Builtin {
	return starlark.NewBuiltin(name, func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kw []starlark.Tuple) (starlark.Value, error) {
		if len(args) > 0 {
			return nil, fmt.Errorf("%s: keyword arguments only", name)
		}
		m := map[string]any{}
		for _, kv := range kw {
			jv, err := toJSON(kv[1])
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			m[string(kv[0].(starlark.String))] = jv
		}
		text, err := c.ask(msg{T: "call", Name: name, Args: m})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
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

func (c *child) llmBuiltin() *starlark.Builtin {
	return starlark.NewBuiltin("llm_query", func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kw []starlark.Tuple) (starlark.Value, error) {
		var prompt string
		var data starlark.Value = starlark.None
		maxTok := 800
		if err := starlark.UnpackArgs("llm_query", args, kw, "prompt", &prompt, "data?", &data, "max_tokens?", &maxTok); err != nil {
			return nil, err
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
		if len(content) > MaxLLMInput { // the parent checks again; this one spares the pipe
			return nil, fmt.Errorf("llm_query: prompt plus data is %d bytes, over the %d byte limit; slice the data first", len(content), MaxLLMInput)
		}
		text, err := c.ask(msg{T: "llm", Text: content, Max: maxTok})
		if err != nil {
			return nil, err
		}
		return starlark.String(text), nil
	})
}
