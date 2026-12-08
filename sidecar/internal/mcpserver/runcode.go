package mcpserver

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/MohammadBnei/agent-fleet/sidecar/internal/coderun"
)

// codeTools are the tools a run_code script may call in v1 (ADR-0090 §2):
// reads only. A tool with an effect joins this list only on eval evidence.
var codeTools = []string{"journal_search", "list_shared_files", "list_sessions", "list_responder_cards",
	"query_metrics", "view_logs", "kubectl_read", "wait_for_result"}

// DefaultCodeModel is llm_query's model until a definition can name one.
// TODO(ADR-0090 §3): read the definition's codeMode.llmModel; the agent spec
// has no such field yet.
const DefaultCodeModel = "deepseek-v4-1-flash"

// Option tunes New.
type Option func(*options)

type options struct{ llm *coderun.LLM }

// WithLLM gives run_code an llm_query when the session holds a gateway key.
func WithLLM(l *coderun.LLM) Option { return func(o *options) { o.llm = l } }

const runCodeDoc = `Run a Starlark (Python-like) script that calls this session's read tools and returns only what it prints, plus a top-level variable named result (JSON). Use it to read, filter and summarise several things in ONE call; print summaries, not raw data.
Tool results arrive as dicts/lists when the tool returns JSON, else as a string. Integers beyond 64 bits are kept exact in the script but come out as strings in result and json_encode. Arguments are keyword-only, with the tool's own argument names. help() returns the names this run can call. No shell, imports, files or network: git and repo work stay in Bash outside the script. Limits per run: 60 s, 50 tool calls, 8 KB printed output.
Functions available to this session:`

const llmDoc = "\n- llm_query(prompt, data=None, max_tokens=800) -> str: a cheap model reads prompt plus data (any value) and answers; at most 10 calls and 20k output tokens a run. Use it to summarise or classify large data without printing it.\n- json_encode(value) -> str"

// runCode is the run_code tool. base is the grant filter (nil = no grants:
// every tool). An inner call runs the tool's own registered handler, and only
// for a tool base lets through, so it is exactly as callable as a direct call.
type runCode struct {
	s    *server.MCPServer // set by register, after the server exists
	base server.ToolFilterFunc
	llm  *coderun.LLM
}

// available is the read tools this session may call, from the same filter tools/list uses.
func (rc *runCode) available(ctx context.Context) []mcp.Tool {
	var all []mcp.Tool
	registered := rc.s.ListTools()
	for _, n := range codeTools {
		if st, ok := registered[n]; ok {
			all = append(all, st.Tool)
		}
	}
	if rc.base == nil {
		return all
	}
	return rc.base(ctx, all)
}

// filter is the server's tool filter: the grant narrowing, then run_code's
// per-session description (the tools actually callable plus llm_query).
func (rc *runCode) filter(ctx context.Context, tools []mcp.Tool) []mcp.Tool {
	if rc.base != nil {
		tools = rc.base(ctx, tools)
	}
	for i, t := range tools {
		if t.Name != "run_code" {
			continue
		}
		var b strings.Builder
		b.WriteString(runCodeDoc)
		for _, a := range rc.available(ctx) {
			b.WriteString("\n- " + signature(a))
		}
		if rc.llm.Available() {
			b.WriteString(llmDoc)
		} else {
			b.WriteString("\n- json_encode(value) -> str")
		}
		tools[i].Description = b.String()
	}
	return tools
}

func (rc *runCode) register(s *server.MCPServer) {
	rc.s = s
	s.AddTool(mcp.NewTool("run_code",
		mcp.WithDescription(runCodeDoc),
		mcp.WithString("script", mcp.Required(), mcp.Description("Starlark source")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		script, err := req.RequireString("script")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		registered := s.ListTools()
		var funcs []coderun.Func
		for _, t := range rc.available(ctx) {
			name, handler := t.Name, registered[t.Name].Handler
			funcs = append(funcs, coderun.Func{Name: name, Call: func(ctx context.Context, args map[string]any) (string, error) {
				var r mcp.CallToolRequest
				r.Params.Name = name
				r.Params.Arguments = args
				res, err := handler(ctx, r)
				if err != nil {
					return "", err
				}
				return resultText(res)
			}})
		}
		out, isErr := coderun.Run(ctx, script, funcs, rc.llm)
		if isErr {
			return mcp.NewToolResultError(out), nil
		}
		return mcp.NewToolResultText(out), nil
	})
}

// resultText is a tool result's text, or its refusal as an error.
func resultText(res *mcp.CallToolResult) (string, error) {
	if res == nil {
		return "", nil
	}
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	text := strings.Join(parts, "\n")
	if res.IsError {
		return "", fmt.Errorf("%s", text)
	}
	return text, nil
}

// signature renders "name(arg, opt=...) - first sentence" from a tool's schema.
func signature(t mcp.Tool) string {
	req := map[string]bool{}
	for _, r := range t.InputSchema.Required {
		req[r] = true
	}
	keys := make([]string, 0, len(t.InputSchema.Properties))
	for k := range t.InputSchema.Properties {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if req[keys[i]] != req[keys[j]] {
			return req[keys[i]]
		}
		return keys[i] < keys[j]
	})
	for i, k := range keys {
		if !req[k] {
			keys[i] = k + "=None"
		}
	}
	first, _, _ := strings.Cut(t.Description, ". ")
	return fmt.Sprintf("%s(%s) - %s", t.Name, strings.Join(keys, ", "), first)
}
