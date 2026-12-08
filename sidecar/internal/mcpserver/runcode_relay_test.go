package mcpserver

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/MohammadBnei/agent-fleet/sidecar/internal/coderun"
)

// fakeWorkerFn answers every relayed call with answer until the test ends.
func fakeWorkerFn(t *testing.T, r *coderun.Relay, answer func(coderun.Call) coderun.Answer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		for {
			c, ok := r.Next(ctx)
			if !ok {
				return
			}
			r.Resolve(c.ID, answer(c))
		}
	}()
}

// effectFixture: a server with one read and one effect tool, run_code, a grant, and a relay.
func effectFixture(granted []string, relay *coderun.Relay, calls *[]string) *server.MCPServer {
	rc := &runCode{base: grantFilter(func(context.Context) ([]string, bool, error) { return granted, true, nil }), relay: relay}
	s := server.NewMCPServer("t", "0", server.WithToolFilter(rc.filter))
	for _, n := range []string{"list_sessions", "send_message", "AskUserQuestion"} {
		s.AddTool(mcp.NewTool(n, mcp.WithDescription("Does "+n+".")),
			func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				*calls = append(*calls, r.Params.Name)
				return mcp.NewToolResultText(`{"ok":true}`), nil
			})
	}
	rc.register(s)
	return s
}

func TestRunCodeEffectToolGrantedAndChecked(t *testing.T) {
	relay := coderun.NewRelay()
	var checked []string
	fakeWorkerFn(t, relay, func(c coderun.Call) coderun.Answer {
		checked = append(checked, c.Tool)
		return coderun.Answer{}
	})
	var calls []string
	s := effectFixture([]string{"run_code", "send_message", "AskUserQuestion"}, relay, &calls)
	out, isErr := runScript(t, s, "result = send_message(text='hi')")
	if isErr || !strings.Contains(out, `result = {"ok":true}`) || len(calls) != 1 {
		t.Fatalf("out=%q calls=%v", out, calls)
	}
	if len(checked) != 1 || checked[0] != "mcp__agent-fleet-sidecar__send_message" {
		t.Fatalf("the worker's gate saw %v", checked)
	}
	// granted AskUserQuestion is still not in the script
	if out, isErr = runScript(t, s, "AskUserQuestion()"); !isErr || !strings.Contains(out, "undefined") {
		t.Fatalf("AskUserQuestion: %q", out)
	}
	if out, isErr = runScript(t, s, "run_code(script='1')"); !isErr || !strings.Contains(out, "undefined") {
		t.Fatalf("run_code: %q", out)
	}
}

func TestRunCodeEffectToolNotGrantedIsAbsent(t *testing.T) {
	var calls []string
	s := effectFixture([]string{"run_code", "list_sessions"}, nil, &calls)
	out, isErr := runScript(t, s, "send_message(text='hi')")
	if !isErr || !strings.Contains(out, "undefined") || len(calls) != 0 {
		t.Fatalf("out=%q calls=%v", out, calls)
	}
}

func TestRunCodeEffectRefusedByGateDoesNotRun(t *testing.T) {
	relay := coderun.NewRelay()
	fakeWorkerFn(t, relay, func(coderun.Call) coderun.Answer {
		return coderun.Answer{Error: "needs approval: plan mode"}
	})
	var calls []string
	s := effectFixture([]string{"run_code", "send_message"}, relay, &calls)
	out, isErr := runScript(t, s, "send_message(text='hi')")
	if !isErr || !strings.Contains(out, "needs approval: plan mode") || len(calls) != 0 {
		t.Fatalf("out=%q calls=%v", out, calls)
	}
}

func TestRunCodeEffectCap(t *testing.T) {
	var calls []string
	s := effectFixture([]string{"run_code", "send_message", "list_sessions"}, nil, &calls)
	// reads do not count against the effect cap
	out, isErr := runScript(t, s, "for i in range(20):\n  list_sessions()\nfor i in range(11):\n  send_message(text='x')")
	if !isErr || !strings.Contains(out, "effect call budget (10) spent") || len(calls) != 30 {
		t.Fatalf("out=%q calls=%d", out, len(calls))
	}
}

// Every registered tool is tagged read or effect, or named as never in a script.
func TestScriptToolsTagEveryTool(t *testing.T) {
	s := newMCPServer(nil, &fakeMem{}, &KubeRead{})
	for n := range s.ListTools() {
		if _, ok := scriptTools[n]; !ok && !notInScript[n] {
			t.Errorf("%s: tag it in scriptTools (read or effect) or add it to notInScript", n)
		}
	}
	out, isErr := runScript(t, s, "result = help()")
	if isErr || strings.Contains(out, "AskUserQuestion") || strings.Contains(out, `"run_code"`) ||
		!strings.Contains(out, `"bash"`) || !strings.Contains(out, `"send_message"`) {
		t.Fatalf("help: %q", out)
	}
}

func TestRunCodeBuiltinRoundTrip(t *testing.T) {
	relay := coderun.NewRelay()
	got := make(chan coderun.Call, 10)
	fakeWorkerFn(t, relay, func(c coderun.Call) coderun.Answer {
		got <- c
		if cmd, _ := c.Input["command"].(string); strings.Contains(cmd, "rm ") {
			return coderun.Answer{Error: "needs approval: rm asks a human"}
		}
		return coderun.Answer{Text: "hello\n[exit 0]"}
	})
	var calls []string
	s := effectFixture([]string{"run_code"}, relay, &calls)
	out, isErr := runScript(t, s, "result = bash(command='echo hello', timeout=5)")
	if isErr || !strings.Contains(out, `hello\n[exit 0]`) {
		t.Fatalf("out=%q", out)
	}
	c := <-got
	if c.Tool != "Bash" || c.Input["command"] != "echo hello" || c.Input["timeout"] != float64(5000) && c.Input["timeout"] != int64(5000) {
		t.Fatalf("call %+v", c)
	}
	if out, isErr = runScript(t, s, "bash(command='rm -rf x')"); !isErr || !strings.Contains(out, "needs approval: rm") {
		t.Fatalf("out=%q", out)
	}
	if out, isErr = runScript(t, s, "read(file='x')"); !isErr || !strings.Contains(out, `unexpected argument "file"`) {
		t.Fatalf("out=%q", out)
	}
	<-got // the rm call
	if out, isErr = runScript(t, s, "edit(path='a', old='x', new='y')"); isErr {
		t.Fatalf("out=%q", out)
	}
	if c = <-got; c.Tool != "Edit" || c.Input["file_path"] != "a" || c.Input["old_string"] != "x" || c.Input["new_string"] != "y" {
		t.Fatalf("edit call %+v", c)
	}
}

func TestBashTimeoutClamped(t *testing.T) {
	bi := builtins[0]
	in, err := bi.input(context.Background(), map[string]any{"command": "x", "timeout": 500})
	if err != nil || in["timeout"] != int64(120_000) {
		t.Fatalf("in=%v err=%v", in, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	in, _ = bi.input(ctx, map[string]any{"command": "x"})
	if ms := in["timeout"].(int64); ms > 28_000 || ms < 27_000 {
		t.Fatalf("timeout %d ms, want under the run's 28 s left", ms)
	}
	if _, err = bi.input(context.Background(), map[string]any{"command": "x", "timeout": -1}); err == nil {
		t.Fatal("negative timeout accepted")
	}
}

func TestRelayTimeouts(t *testing.T) {
	r := coderun.NewRelay()
	r.Pickup = 50 * time.Millisecond
	if _, err := r.Do(context.Background(), coderun.Call{Tool: "Bash"}); err == nil || !strings.Contains(err.Error(), "no worker") {
		t.Fatalf("no worker: %v", err)
	}
	// a worker that takes the call and never answers: the run's deadline ends it
	go func() { r.Next(context.Background()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	r.Pickup = time.Second
	if _, err := r.Do(ctx, coderun.Call{Tool: "Bash"}); err == nil || !strings.Contains(err.Error(), "while the worker ran") {
		t.Fatalf("no answer: %v", err)
	}
	if r.Resolve("nope", coderun.Answer{}) {
		t.Fatal("resolved an unknown call")
	}
}
