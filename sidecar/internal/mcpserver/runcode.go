package mcpserver

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/MohammadBnei/agent-fleet/sidecar/internal/coderun"
)

// scriptTools tags every sidecar tool a run_code script may call (ADR-0090
// §2): false reads, true has an effect and counts against coderun.MaxEffects.
// Every effect here is one a direct call never asks a human for, in any mode,
// so a script needs no gate answer for it. A tool missing here is not in the
// script (notInScript, and any new tool until it is tagged:
// TestScriptToolsTagEveryTool).
var scriptTools = map[string]bool{
	"journal_search": false, "list_shared_files": false, "list_sessions": false,
	"forge_list": false, "forge_read": false, "forge_ci": false,
	"query_metrics": false, "view_logs": false, "wait_for_result": false,
	"wait_for_messages": false, "wait_for_agent": false, "get_shared_file_download_url": false,
	"send_message": true, "get_shared_file_upload_url": true, "journal_write": true, "memory_write": true,
	"set_session_meta": true, "draft_card": true, "submit_review": true,
	"spawn_worker": true, "open_issue": true, "speak": true, "forge_comment": true,
}

// notInScript are the registered tools a script never sees: AskUserQuestion
// (no human question from a script), run_code (no recursion), and the tools a
// direct call asks a human for in plan mode (the worker's
// PLAN_MODE_STILL_ASKS; worker/src/scriptTools.test.ts checks the two agree).
// A script cannot ask, and the local API that would carry a gate answer is
// unauthenticated loopback, so those stay direct calls.
var notInScript = map[string]bool{"AskUserQuestion": true, "run_code": true,
	"prompt_agent": true, "delete_shared_file": true, "expose": true, "unexpose": true,
	"request_service": true, "publish_event": true,
	"arrange": true, "propose_work": true, "show": true} // arrange is a direct call: the page reads it from the thread, not from inside a script

// builtin is one Claude Code tool a script calls through the worker's gate
// (ADR-0090 §2b): the script's name, the tool, its doc line, and the script's
// keyword names mapped to the tool's own input names.
type builtin struct {
	name, tool, doc string
	args            map[string]string
}

var builtins = []builtin{
	{"bash", "Bash", "bash(command, timeout=60) - run a shell command in the workspace, as the Bash tool would; timeout in seconds, cut to what is left of the run's 60 s, so run anything longer with the Bash tool; returns the output (64 KB at most), ending with [exit N] or [timed out after N s]",
		map[string]string{"command": "command", "timeout": "timeout"}},
	{"read", "Read", "read(path, offset=None, limit=None) - a file's text from line offset (1-based), limit lines (64 KB at most)",
		map[string]string{"path": "file_path", "offset": "offset", "limit": "limit"}},
	{"write", "Write", "write(path, content) - write a file in the workspace",
		map[string]string{"path": "file_path", "content": "content"}},
	{"edit", "Edit", "edit(path, old, new, replace_all=False) - replace old with new in a workspace file; old must be unique unless replace_all",
		map[string]string{"path": "file_path", "old": "old_string", "new": "new_string", "replace_all": "replace_all"}},
	{"grep", "Grep", "grep(pattern, path=None, glob=None) - matching lines as path:line:text (64 KB at most)",
		map[string]string{"pattern": "pattern", "path": "path", "glob": "glob"}},
	{"glob", "Glob", "glob(pattern, path=None) - matching file paths, one per line (1000 at most)",
		map[string]string{"pattern": "pattern", "path": "path"}},
}

// maxBashTimeout bounds one bash call; the run's wall time bounds it too.
const maxBashTimeout = 120 * time.Second

// DefaultCodeModel is llm_query's model until a definition can name one.
// TODO(ADR-0090 §3): read the definition's codeMode.llmModel; the agent spec
// has no such field yet.
const DefaultCodeModel = "deepseek-v4-1-flash"

// Option tunes New.
type Option func(*options)

type options struct {
	llm   *coderun.LLM
	relay *coderun.Relay
	note  OpenNote
}

// WithLLM gives run_code an llm_query when the session holds a gateway key.
func WithLLM(l *coderun.LLM) Option { return func(o *options) { o.llm = l } }

// WithRelay replaces the relay to the worker (tests); the default is coderun.Worker.
func WithRelay(r *coderun.Relay) Option { return func(o *options) { o.relay = r } }

// runCodeExample is in the description; TestRunCodeExampleRuns runs it.
const runCodeExample = `edit(path="a.go", old="x := 1", new="x := 2")
out = bash(command="rtk go test ./pkg/...")
if out.endswith("[exit 0]"):
    print(bash(command="git commit -qam 'fix: set x' && git push -u origin HEAD"))
else:
    print(out[-3000:])`

const runCodeDoc = `Run a Starlark script that calls this session's tools, and get back only what it prints plus a top-level variable named result (as JSON). Use it whenever you can already name the next call: read, decide and act in ONE call. Example:

` + runCodeExample + `

Starlark looks like Python but is not. These do not exist; write the form after the colon:
- import, so no re, json, time or os: "x" in s, s.split(), s.find(), json_encode(v), bash(command="sleep 10"); for a regex, grep() or bash
- isinstance(v, str): type(v) == "string" (also "list", "dict", "int", "NoneType")
- any(x in l for x in xs): any([x in l for x in xs]), always with the brackets
- f-strings, and widths such as "%-10s" or "%.2f": "%s %d" % (a, b)
- try, raise, with, class, is, sum, round, **, a < b < c, "a" "b" side by side: use == None, loops and +
- for c in text: for line in text.splitlines()
- "\d" or "\." in a plain string: r"\d"
Calls take keyword arguments only: read(path="x"), never read("x").

A tool result is a dict or list when it is JSON, else a string. bash does not fail the script: its output ends with "[exit N]" or "[timed out after N s]". After a pipe N is the last command's, so never pipe a command whose exit you check (no "| tail"): cut the output in the script, out[-3000:]. Any other tool error stops the script, and the calls before it have already happened, so rerun only the rest. A call that would ask a human fails with "needs approval: ..."; do that one outside the script. Limits per run: 60 s in total, 50 tool calls of which 10 with an effect (sending, spawning, publishing, writing through a sidecar tool), 8 KB printed. help() returns the names this run can call.
Functions available to this session:`

const llmDoc = "\n- llm_query(prompt, data=None, max_tokens=800) -> str: a cheap model reads prompt plus data (any value) and answers; at most 10 calls and 20k output tokens a run. Use it to summarise or classify large data without printing it.\n- json_encode(value) -> str"

// runCode is the run_code tool. base is the grant filter (nil = no grants:
// every tool). An inner call runs the tool's own registered handler, and only
// for a tool base lets through, so it is exactly as callable as a direct call.
type runCode struct {
	s     *server.MCPServer // set by register, after the server exists
	base  server.ToolFilterFunc
	llm   *coderun.LLM
	relay *coderun.Relay // nil: no built-ins
	note  OpenNote       // nil: no records of its own
	voice granted        // whether the session is the voice: only its records carry log lines (nil grants, as in a test)
}

// available is the sidecar tools this session's scripts may call, from the same filter tools/list uses.
func (rc *runCode) available(ctx context.Context) []mcp.Tool {
	var all []mcp.Tool
	for n, st := range rc.s.ListTools() {
		if _, ok := scriptTools[n]; ok {
			all = append(all, st.Tool)
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Name < all[j].Name })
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
		// Claude Code cuts a description at 4096 characters (TestRunCodeDescriptionFits), so what is documented only here comes first.
		if rc.relay != nil {
			for _, bi := range builtins {
				b.WriteString("\n- " + bi.doc)
			}
		}
		if rc.llm.Available() {
			b.WriteString(llmDoc)
		} else {
			b.WriteString("\n- json_encode(value) -> str")
		}
		if av := rc.available(ctx); len(av) > 0 {
			b.WriteString("\nAnd these tools of yours, each described in your tool list:")
			for _, a := range av {
				b.WriteString("\n- " + signature(a))
			}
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
			funcs = append(funcs, coderun.Func{Name: name, Effect: scriptTools[name], Call: func(ctx context.Context, args map[string]any) (string, error) {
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
		if rc.relay != nil {
			for _, bi := range builtins {
				funcs = append(funcs, coderun.Func{Name: bi.name, Call: func(ctx context.Context, args map[string]any) (string, error) {
					in, err := bi.input(ctx, args)
					if err != nil {
						return "", err
					}
					return rc.relay.Do(ctx, coderun.Call{Tool: bi.tool, Input: in})
				}})
			}
		}
		if rc.note != nil {
			box := &wholeBox{}
			ctx = withWholeBox(ctx, box)
			obs, stop := rc.note(ctx).observer(viaRunCode, box, !rc.voice.refuses(ctx))
			defer stop()
			ctx = coderun.WithObserver(ctx, obs)
		}
		out, isErr := coderun.Run(ctx, script, funcs, rc.llm)
		if isErr {
			return mcp.NewToolResultError(out), nil
		}
		return mcp.NewToolResultText(out), nil
	})
}

// input maps the script's keywords to the tool's input. bash's timeout is
// seconds in the script and milliseconds in the Bash tool's input, clamped to
// maxBashTimeout and to what is left of the run.
func (bi builtin) input(ctx context.Context, args map[string]any) (map[string]any, error) {
	in := map[string]any{}
	for k, v := range args {
		to, ok := bi.args[k]
		if !ok && slices.Contains(slices.Collect(maps.Values(bi.args)), k) {
			to, ok = k, true // Claude Code's own name for it (file_path, old_string, ...)
		}
		if !ok {
			return nil, fmt.Errorf("unexpected argument %q", k)
		}
		if _, dup := in[to]; dup {
			return nil, fmt.Errorf("argument %q given twice", k)
		}
		in[to] = v
	}
	if bi.tool != "Bash" {
		return in, nil
	}
	timeout := 60 * time.Second
	if v, ok := in["timeout"]; ok {
		secs, err := strconv.ParseFloat(fmt.Sprint(v), 64)
		if err != nil || secs <= 0 {
			return nil, fmt.Errorf("timeout must be a positive number of seconds")
		}
		timeout = time.Duration(secs * float64(time.Second))
	}
	timeout = min(timeout, maxBashTimeout)
	if dl, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(dl)-2*time.Second)
	}
	if timeout <= 0 {
		return nil, fmt.Errorf("no wall time left for bash")
	}
	in["timeout"] = timeout.Milliseconds()
	return in, nil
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

// signature renders "name(arg, opt=None)" from a tool's schema.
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
	return fmt.Sprintf("%s(%s)", t.Name, strings.Join(keys, ", "))
}
