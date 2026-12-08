package mcpserver

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

type fakeReach struct {
	def, input, thread, repo, title, body, since string
	text, face, query, startEnd                  string
	step                                         int32
	wait, limit                                  int32
	err                                          error
}

func (f *fakeReach) SpawnWorker(_ context.Context, def, input, _ string) (*agentfleetv1.SpawnWorkerResponse, error) {
	f.def, f.input = def, input
	return &agentfleetv1.SpawnWorkerResponse{ThreadId: "t1"}, f.err
}

func (f *fakeReach) WaitForResult(_ context.Context, id string, wait int32) (*agentfleetv1.WaitForResultResponse, error) {
	f.thread, f.wait = id, wait
	return &agentfleetv1.WaitForResultResponse{State: "done", ResultText: "all green", Error: &agentfleetv1.Status{Code: "X", Message: "m"}}, f.err
}

func (f *fakeReach) OpenIssue(_ context.Context, repo, title, body, _ string) (*agentfleetv1.OpenIssueResponse, error) {
	f.repo, f.title, f.body = repo, title, body
	return &agentfleetv1.OpenIssueResponse{Url: "https://github.com/o/r/issues/4"}, f.err
}

func (f *fakeReach) ForgeList(_ context.Context, repo, kind, state string) (*agentfleetv1.ListForgeItemsResponse, error) {
	f.repo, f.title, f.body = repo, kind, state
	return &agentfleetv1.ListForgeItemsResponse{Items: []*agentfleetv1.ForgeItem{{Number: 3, Title: "[withheld: author x]", Author: "x"}}}, f.err
}

func (f *fakeReach) ForgeRead(_ context.Context, repo, kind string, n int64) (*agentfleetv1.ReadForgeItemResponse, error) {
	f.repo, f.title, f.wait = repo, kind, int32(n)
	return &agentfleetv1.ReadForgeItemResponse{Item: &agentfleetv1.ForgeItem{Number: n, Body: "[withheld: author x]"}}, f.err
}

func (f *fakeReach) ForgeCI(_ context.Context, repo, kind string, run, job int64, ref string) (*agentfleetv1.ReadForgeCIResponse, error) {
	f.repo, f.title, f.body, f.wait = repo, kind, ref, int32(run+job)
	return &agentfleetv1.ReadForgeCIResponse{Runs: []*agentfleetv1.ForgeCIRun{{Id: 1, Title: "[withheld: author untrusted]"}}}, f.err
}

func (f *fakeReach) ForgeComment(_ context.Context, repo string, n int64, body, _ string) (*agentfleetv1.CommentForgeItemResponse, error) {
	f.repo, f.wait, f.body = repo, int32(n), body
	return &agentfleetv1.CommentForgeItemResponse{Url: "https://git/c/1"}, f.err
}

func (f *fakeReach) ListResponderCards(_ context.Context, since string, limit int32) (*agentfleetv1.ListResponderCardsResponse, error) {
	f.since, f.limit = since, limit
	return &agentfleetv1.ListResponderCardsResponse{Cards: []*agentfleetv1.ResponderCard{{Id: "c1", Kind: "card", State: "open"}}}, f.err
}

func (f *fakeReach) Speak(_ context.Context, text, face, _ string) (bool, error) {
	f.text, f.face = text, face
	return true, f.err
}

func (f *fakeReach) QueryMetrics(_ context.Context, q, start, end string, step int32) (string, error) {
	f.query, f.startEnd, f.step = q, start+"|"+end, step
	return `{"resultType":"vector","result":[]}`, f.err
}

func callTool(t *testing.T, h func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error), args map[string]any) (string, bool) {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = args
	res, err := h(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return res.Content[0].(mcp.TextContent).Text, res.IsError
}

// docs/adr/0084 §6: the four reach tools are registered in every sidecar (core refuses without the grant) and
// forward their arguments, with the session never the agent's to set.
func TestReachTools(t *testing.T) {
	listed := map[string]bool{}
	for _, tl := range newMCPServer(nil, nil, nil).ListTools() {
		listed[tl.Tool.Name] = true
	}
	for _, n := range []string{"spawn_worker", "wait_for_result", "open_issue", "list_responder_cards", "query_metrics", "speak", "forge_list", "forge_read", "forge_comment", "forge_ci"} {
		if !listed[n] {
			t.Errorf("%s is not registered", n)
		}
	}
	f := &fakeReach{}
	if txt, isErr := callTool(t, spawnWorkerHandler(f), map[string]any{"definition": "w", "input": "go"}); isErr || !strings.Contains(txt, `"threadId":"t1"`) || f.def != "w" || f.input != "go" {
		t.Errorf("spawn: %q %v %+v", txt, isErr, f)
	}
	if txt, isErr := callTool(t, waitForResultHandler(f), map[string]any{"threadId": "t1", "waitSeconds": 30}); isErr || !strings.Contains(txt, `"state":"done"`) || !strings.Contains(txt, "all green") || f.thread != "t1" || f.wait != 30 {
		t.Errorf("wait: %q %v %+v", txt, isErr, f)
	}
	if txt, isErr := callTool(t, openIssueHandler(f), map[string]any{"repo": "o/r", "title": "T", "body": "B"}); isErr || !strings.Contains(txt, "issues/4") || f.repo != "o/r" || f.title != "T" || f.body != "B" {
		t.Errorf("issue: %q %v %+v", txt, isErr, f)
	}
	if txt, isErr := callTool(t, listResponderCardsHandler(f), map[string]any{"since": "2026-01-01T00:00:00Z", "limit": 5}); isErr || !strings.Contains(txt, `"id":"c1"`) || f.since != "2026-01-01T00:00:00Z" || f.limit != 5 {
		t.Errorf("cards: %q %v %+v", txt, isErr, f)
	}
	if txt, isErr := callTool(t, forgeListHandler(f), map[string]any{"repo": "o/r", "kind": "pulls", "state": "all"}); isErr || !strings.Contains(txt, "[withheld: author x]") || f.repo != "o/r" || f.title != "pulls" || f.body != "all" {
		t.Errorf("forge_list: %q %v %+v", txt, isErr, f)
	}
	if txt, isErr := callTool(t, forgeReadHandler(f), map[string]any{"repo": "o/r", "kind": "issues", "number": 9}); isErr || !strings.Contains(txt, `"number":9`) || f.wait != 9 {
		t.Errorf("forge_read: %q %v %+v", txt, isErr, f)
	}
	if txt, isErr := callTool(t, forgeCIHandler(f), map[string]any{"repo": "o/r", "kind": "statuses", "ref": "abc", "run_id": 2, "job_id": 3}); isErr || !strings.Contains(txt, "withheld") || f.title != "statuses" || f.body != "abc" || f.wait != 5 {
		t.Errorf("forge_ci: %q %v %+v", txt, isErr, f)
	}
	if txt, isErr := callTool(t, forgeCommentHandler(f), map[string]any{"repo": "o/r", "number": 4, "body": "ok"}); isErr || !strings.Contains(txt, "c/1") || f.wait != 4 || f.body != "ok" {
		t.Errorf("forge_comment: %q %v %+v", txt, isErr, f)
	}
	for name, h := range map[string]func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error){"list": forgeListHandler(f), "ci": forgeCIHandler(f), "read": forgeReadHandler(f), "comment": forgeCommentHandler(f)} {
		if _, isErr := callTool(t, h, map[string]any{}); !isErr {
			t.Errorf("forge %s with no arguments must be refused here", name)
		}
	}
	if txt, isErr := callTool(t, queryMetricsHandler(f), map[string]any{"query": "up", "start": "2026-01-01T00:00:00Z", "step_seconds": 30}); isErr || !strings.Contains(txt, "vector") || f.query != "up" || f.startEnd != "2026-01-01T00:00:00Z|" || f.step != 30 {
		t.Errorf("metrics: %q %v %+v", txt, isErr, f)
	}
	if _, isErr := callTool(t, queryMetricsHandler(f), map[string]any{}); !isErr {
		t.Error("query_metrics with no query must be refused here")
	}
	if txt, isErr := callTool(t, speakHandler(f), map[string]any{"text": "good morning", "face": "happy"}); isErr || !strings.Contains(txt, `"delivered":true`) || f.text != "good morning" || f.face != "happy" {
		t.Errorf("speak: %q %v %+v", txt, isErr, f)
	}
	for name, h := range map[string]func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error){
		"spawn": spawnWorkerHandler(f), "wait": waitForResultHandler(f), "issue": openIssueHandler(f), "speak": speakHandler(f),
	} {
		if _, isErr := callTool(t, h, map[string]any{}); !isErr {
			t.Errorf("%s with no arguments must be refused here", name)
		}
	}
	f.err = errors.New("core refused")
	for name, h := range map[string]func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error){
		"spawn": spawnWorkerHandler(f), "wait": waitForResultHandler(f), "issue": openIssueHandler(f), "cards": listResponderCardsHandler(f), "metrics": queryMetricsHandler(f), "speak": speakHandler(f),
	} {
		if txt, isErr := callTool(t, h, map[string]any{"definition": "w", "input": "x", "threadId": "t", "repo": "o/r", "title": "T", "text": "hi", "query": "up"}); !isErr || !strings.Contains(txt, "core refused") {
			t.Errorf("%s: core's refusal must reach the agent, got %q", name, txt)
		}
	}
}
