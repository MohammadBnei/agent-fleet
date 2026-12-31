package mcpserver

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// mockCoreClient is a test double for coreclient.Client
type mockCoreClient struct {
	viewLogsFunc func(ctx context.Context, component, appName, namespace, level, duration string, limit int32, startTime, endTime string) (string, error)
}

func (m *mockCoreClient) ViewLogs(ctx context.Context, component, appName, namespace, level, duration string, limit int32, startTime, endTime, job, actionsTask, repo string) (string, error) {
	if m.viewLogsFunc != nil {
		return m.viewLogsFunc(ctx, component, appName, namespace, level, duration, limit, startTime, endTime)
	}
	return "", nil
}

func TestViewLogsHandler(t *testing.T) {
	tests := []struct {
		name        string
		params      map[string]any
		mockResult  string
		wantErr     bool
		checkResult func(t *testing.T, result *mcp.CallToolResult)
	}{
		{
			name: "successful worker logs",
			params: map[string]any{
				"component": "worker",
				"level":     "error",
				"duration":  "1h",
				"limit":     float64(50),
			},
			mockResult: "Timestamp | Level | Message\n---\n2024-01-01 10:00:00 | error | test error\n",
			wantErr:    false,
			checkResult: func(t *testing.T, result *mcp.CallToolResult) {
				if len(result.Content) == 0 {
					t.Fatal("expected content, got empty")
				}
				text, ok := result.Content[0].(mcp.TextContent)
				if !ok {
					t.Fatalf("expected TextContent, got %T", result.Content[0])
				}
				if !strings.Contains(text.Text, "test error") {
					t.Error("output should contain 'test error'")
				}
			},
		},
		{
			name: "deployed app logs",
			params: map[string]any{
				"component": "app",
				"app_name":  "dream-analyst",
				"namespace": "default",
			},
			mockResult: "Timestamp | Level | Message\n---\n2024-01-01 10:00:00 | info | app started\n",
			wantErr:    false,
			checkResult: func(t *testing.T, result *mcp.CallToolResult) {
				if len(result.Content) == 0 {
					t.Fatal("expected content, got empty")
				}
				text, ok := result.Content[0].(mcp.TextContent)
				if !ok {
					t.Fatalf("expected TextContent, got %T", result.Content[0])
				}
				if !strings.Contains(text.Text, "app started") {
					t.Error("output should contain 'app started'")
				}
			},
		},
		{
			// A cap that silently drops the tail is worse than no cap: the
			// agent reasons from partial logs believing it saw the window it
			// asked for. The notice, and the fact that it names the existing
			// filtering parameters, is the actual contract here (ADR-0046).
			name: "oversized logs are truncated with a recovery hint",
			params: map[string]any{
				"component": "worker",
			},
			mockResult: strings.Repeat("2024-01-01 10:00:00 | info | noisy line\n", 2000),
			wantErr:    false,
			checkResult: func(t *testing.T, result *mcp.CallToolResult) {
				text, ok := result.Content[0].(mcp.TextContent)
				if !ok {
					t.Fatalf("expected TextContent, got %T", result.Content[0])
				}
				if len(text.Text) > maxLogsBytes+500 {
					t.Errorf("result is %d bytes, expected roughly maxLogsBytes (%d) plus a short notice", len(text.Text), maxLogsBytes)
				}
				if !strings.Contains(text.Text, "OUTPUT TRUNCATED") {
					t.Error("truncated output must say so — silent truncation is the failure mode this guards")
				}
				for _, knob := range []string{"limit", "level", "duration", "start_time"} {
					if !strings.Contains(text.Text, knob) {
						t.Errorf("truncation notice should name the %q parameter as a way to narrow the query", knob)
					}
				}
			},
		},
		{
			name:    "missing component",
			params:  map[string]any{},
			wantErr: false, // Returns error result, not error
			checkResult: func(t *testing.T, result *mcp.CallToolResult) {
				if !result.IsError {
					t.Error("expected error result")
				}
			},
		},
		{
			name: "defaults applied",
			params: map[string]any{
				"component": "sidecar",
			},
			mockResult: "No logs found\n",
			wantErr:    false,
			checkResult: func(t *testing.T, result *mcp.CallToolResult) {
				if len(result.Content) == 0 {
					t.Fatal("expected content, got empty")
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockCoreClient{
				viewLogsFunc: func(ctx context.Context, component, appName, namespace, level, duration string, limit int32, startTime, endTime string) (string, error) {
					// Verify defaults are applied correctly
					if component == "sidecar" {
						if namespace != "agent-fleet" {
							t.Errorf("expected default namespace 'agent-fleet', got %s", namespace)
						}
						if duration != "1h" {
							t.Errorf("expected default duration '1h', got %s", duration)
						}
						if limit != 50 {
							t.Errorf("expected default limit 50, got %d", limit)
						}
					}
					return tt.mockResult, nil
				},
			}

			handler := viewLogsHandler(mock)

			// Create CallToolRequest with test parameters
			req := mcp.CallToolRequest{}
			req.Params.Name = "view_logs"
			req.Params.Arguments = tt.params

			result, err := handler(context.Background(), req)

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if tt.checkResult != nil {
				tt.checkResult(t, result)
			}
		})
	}
}

type byCore struct {
	mockCoreClient
	got *agentfleetv1.ViewLogsRequest
}

func (b *byCore) ViewLogsBy(_ context.Context, r *agentfleetv1.ViewLogsRequest) (string, string, error) {
	b.got = r
	return "ok", "", nil
}

// A CI read names the repo it is for, and the handler passes it through: a session reads any fleet repo's CI log,
// the reach forge_ci already has (docs/adr/0091 §1).
func TestViewLogsHandler_CIReadNamesTheRepo(t *testing.T) {
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	core := &byCore{}
	var req mcp.CallToolRequest
	req.Params.Arguments = map[string]any{"job": "forgejo-actions", "actions_task": sha, "repo": "MohammadBnei/other"}
	if res, err := viewLogsHandler(core)(context.Background(), req); err != nil || res.IsError {
		t.Fatalf("%v %v", res, err)
	}
	if core.got.GetJob() != "forgejo-actions" || core.got.GetActionsTask() != sha || core.got.GetRepo() != "MohammadBnei/other" {
		t.Errorf("request: %+v", core.got)
	}
}

// The voice's read reaches core whole: labels, the word, the list, and no namespace the caller did not give.
func TestViewLogsHandler_ByLabels(t *testing.T) {
	core := &byCore{}
	var req mcp.CallToolRequest
	req.Params.Arguments = map[string]any{"labels": map[string]any{"host": "pihole", "unit": "x.service"}, "contains": "NTP", "level": "info", "list": ""}
	if res, err := viewLogsHandler(core)(context.Background(), req); err != nil || res.IsError {
		t.Fatalf("%v %v", res, err)
	}
	want := &agentfleetv1.ViewLogsRequest{Labels: map[string]string{"host": "pihole", "unit": "x.service"}, Contains: "NTP", Level: "info", Duration: "1h", Limit: 50}
	if !reflect.DeepEqual(core.got.GetLabels(), want.Labels) || core.got.GetContains() != "NTP" || core.got.GetNamespace() != "" || core.got.GetComponent() != "" {
		t.Errorf("request: %+v", core.got)
	}
	req.Params.Arguments = map[string]any{"labels": map[string]any{"pod": 3.0}}
	if res, _ := viewLogsHandler(core)(context.Background(), req); !res.IsError {
		t.Error("a label value that is not a string")
	}
	req.Params.Arguments = map[string]any{}
	if res, _ := viewLogsHandler(core)(context.Background(), req); !res.IsError {
		t.Error("nothing named")
	}
	req.Params.Arguments = map[string]any{"component": "app"}
	_, _ = viewLogsHandler(core)(context.Background(), req)
	if core.got.GetNamespace() != "agent-fleet" {
		t.Errorf("a component read keeps its default namespace: %+v", core.got)
	}
	req.Params.Arguments = map[string]any{"job": "forgejo-actions", "namespace": "n", "labels": map[string]any{"repo": "o/r"}}
	_, _ = viewLogsHandler(core)(context.Background(), req)
	if core.got.GetNamespace() != "n" || core.got.GetJob() != "forgejo-actions" || core.got.GetLabels()["repo"] != "o/r" {
		t.Errorf("the namespace the caller gave is dropped when a job is set: %+v", core.got)
	}
	if p, src := where("view_logs", map[string]any{"labels": map[string]any{"pod": "p"}, "namespace": "n"}); p["pod"] != "p" || p["namespace"] != "n" || src != "logs/n" {
		t.Errorf("place: %v %q", p, src)
	}
}
