package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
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
	// set_session_meta-like effect tools are never in the script API, granted or not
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
	if _, ok := newMCPServer(nil, nil, nil).ListTools()["run_code"]; !ok {
		t.Fatal("run_code not registered")
	}
}
