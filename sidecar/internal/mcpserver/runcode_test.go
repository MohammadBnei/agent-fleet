package mcpserver

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/MohammadBnei/agent-fleet/sidecar/internal/coderun"
)

// fixture: a server with two fake read tools and run_code under a grant.
func runCodeFixture(granted []string, calls *[]string) (*runCode, *server.MCPServer) {
	rc := &runCode{base: grantFilter(func(context.Context) ([]string, bool, error) { return granted, true, nil })}
	s := server.NewMCPServer("t", "0", server.WithToolFilter(rc.filter))
	for _, n := range []string{"list_sessions", "view_logs"} {
		s.AddTool(mcp.NewTool(n, mcp.WithDescription("Does "+n+". More."), mcp.WithString("component", mcp.Required())),
			func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				*calls = append(*calls, r.Params.Name)
				if r.Params.Name == "view_logs" {
					return mcp.NewToolResultError("refused: no namespace"), nil
				}
				return mcp.NewToolResultText(`[{"id":"a"},{"id":"b"}]`), nil
			})
	}
	rc.register(s)
	return rc, s
}

func runScript(t *testing.T, s *server.MCPServer, script string) (string, bool) {
	t.Helper()
	var req mcp.CallToolRequest
	req.Params.Name = "run_code"
	req.Params.Arguments = map[string]any{"script": script}
	res, err := s.ListTools()["run_code"].Handler(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	text, _ := res.Content[0].(mcp.TextContent)
	return text.Text, res.IsError
}

func TestRunCodeInnerCallUsesHandler(t *testing.T) {
	var calls []string
	_, s := runCodeFixture([]string{"run_code", "list_sessions", "view_logs"}, &calls)
	out, isErr := runScript(t, s, "result = [x['id'] for x in list_sessions(component='c')]")
	if isErr || !strings.Contains(out, `result = ["a","b"]`) || len(calls) != 1 {
		t.Fatalf("out=%q calls=%v", out, calls)
	}
	// a tool's own refusal reaches the script as an error
	if out, isErr = runScript(t, s, "view_logs(component='c')"); !isErr || !strings.Contains(out, "refused: no namespace") {
		t.Fatalf("got %q", out)
	}
}

func TestRunCodeUngrantedToolDoesNotExist(t *testing.T) {
	var calls []string
	rc, s := runCodeFixture([]string{"run_code", "list_sessions"}, &calls)
	out, isErr := runScript(t, s, "view_logs(component='c')")
	if !isErr || !strings.Contains(out, "undefined") || len(calls) != 0 {
		t.Fatalf("out=%q calls=%v", out, calls)
	}
	// a tool the server does not have is not in the script either
	if out, isErr = runScript(t, s, "send_message(text='x')"); !isErr {
		t.Fatalf("got %q", out)
	}
	// the description lists exactly what is callable
	var desc string
	for _, tl := range rc.filter(context.Background(), []mcp.Tool{s.ListTools()["run_code"].Tool}) {
		desc = tl.Description
	}
	if !strings.Contains(desc, "list_sessions(component)") || strings.Contains(desc, "view_logs") || strings.Contains(desc, "llm_query") {
		t.Fatalf("description:\n%s", desc)
	}
}

func TestRunCodeNotGrantedIsNotListed(t *testing.T) {
	var calls []string
	rc, s := runCodeFixture([]string{"list_sessions"}, &calls)
	var all []mcp.Tool
	for _, st := range s.ListTools() {
		all = append(all, st.Tool)
	}
	if got := names(rc.filter(context.Background(), all)); strings.Join(got, ",") != "list_sessions" {
		t.Fatalf("listed %v", got)
	}
}

func TestRunCodeRegisteredForRepoSession(t *testing.T) {
	if _, ok := newMCPServer(nil, nil).ListTools()["run_code"]; !ok {
		t.Fatal("run_code not registered")
	}
}

// The description's example, with bash run by a real bash (git only recorded): it pushes when the test passes and
// never when it fails. A pipe in the example would hide the failure.
func TestRunCodeExampleRuns(t *testing.T) {
	for code, want := range map[string]string{"0": "pushed", "1": "FAIL a"} {
		r := coderun.NewRelay()
		var git atomic.Int32
		fakeWorkerFn(t, r, func(c coderun.Call) coderun.Answer {
			cmd, _ := c.Input["command"].(string)
			if c.Tool != "Bash" {
				return coderun.Answer{Text: "edited"}
			}
			if strings.HasPrefix(cmd, "git") {
				git.Add(1)
				return coderun.Answer{Text: "pushed\n[exit 0]"}
			}
			x := exec.Command("bash", "-c", "rtk() { echo 'FAIL a'; return "+code+"; }; "+cmd)
			out, _ := x.CombinedOutput()
			return coderun.Answer{Text: fmt.Sprintf("%s[exit %d]", out, x.ProcessState.ExitCode())}
		})
		var calls []string
		out, isErr := runScript(t, effectFixture([]string{"run_code"}, r, &calls), runCodeExample)
		if isErr || !strings.Contains(out, want) || (git.Load() > 0) != (code == "0") {
			t.Errorf("exit %s: git calls %d, %q", code, git.Load(), out)
		}
	}
}

// Claude Code cuts an MCP tool's description at 4096 characters. Every tool a session could be granted, plus llm_query.
func TestRunCodeDescriptionFits(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	rc := &runCode{s: newMCPServer(nil, &fakeMem{}), llm: &coderun.LLM{KeyFile: key}, relay: coderun.NewRelay()}
	d := rc.filter(context.Background(), []mcp.Tool{mcp.NewTool("run_code")})[0].Description
	if len(d) > 4096 || !strings.Contains(d, "- llm_query(") || !strings.Contains(d, "- forge_read(") || !strings.Contains(d, "- glob(") {
		t.Errorf("%d characters:\n%s", len(d), d)
	}
	t.Logf("%d characters", len(d))
}

// What the description says Starlark lacks fails, and the form it offers instead works.
func TestRunCodeDialectClaims(t *testing.T) {
	var calls []string
	s := effectFixture([]string{"run_code", "list_sessions"}, nil, &calls)
	for _, src := range []string{
		"import re", "isinstance('a', str)", "any(x in 'a' for x in ['a'])", "a = 1\nprint(f'{a}')", "print('%-10s' % 'a')",
		"print('%.2f' % 1.5)", "try:\n    pass\nexcept:\n    pass", "raise 1", "with a as b:\n    pass", "class A:\n    pass",
		"print(1 is 1)", "sum([1])", "round(1.5)", "print(2 ** 3)", "print(1 < 2 < 3)", "print('a' 'b')",
		"for c in 'ab':\n    pass", "list_sessions('x')", `print("\d")`, `print("\.")`,
	} {
		if out, isErr := runScript(t, s, src); !isErr {
			t.Errorf("%q works now, the description says it does not: %q", src, out)
		}
	}
	ok := `xs = ["a"]
for line in "a\nb".splitlines():
    if r"\d" != "" and any([x in line for x in xs]) and type(line) == "string" and not line == None:
        print("%s %d" % (line, "ab".find("b")) + json_encode([type([]), type({}), type(1), type(None)]))`
	if out, isErr := runScript(t, s, ok); isErr || !strings.Contains(out, `a 1["list","dict","int","NoneType"]`) {
		t.Errorf("got %q", out)
	}
}
