package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
	"github.com/MohammadBnei/agent-fleet/sidecar/internal/coderun"
)

func facts(t *testing.T, tool, answer string) string {
	t.Helper()
	b, err := json.Marshal(factsOf(tool, answer, nil, maxLogBytes))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// What a find says, from the answers the tools really give: titles, authors, states, names and times; never a body, a
// comment; a withheld title stays the forge's own marker.
func TestFindFacts(t *testing.T) {
	cases := map[string]struct{ tool, answer, want string }{
		"forge_read": {"forge_read", `{"number":12,"title":"Fix the thing","author":"anna","state":"open","labels":["x"],"created":"2026-12-24T10:00:00Z","updated":"2026-12-25T09:30:00Z","body":"BODY","comments":[{"author":"ben","body":"COMMENT"}]}`,
			`{"author":"anna","created":"2026-12-24T10:00:00Z","number":12,"state":"open","title":"Fix the thing","updated":"2026-12-25T09:30:00Z"}`},
		"forge_read untrusted": {"forge_read", `{"number":13,"title":"[withheld: author untrusted]","author":"untrusted","state":"open","body":"[withheld: author untrusted]"}`,
			`{"author":"untrusted","number":13,"state":"open","title":"[withheld: author untrusted]"}`},
		"forge_list": {"forge_list", `{"items":[{"number":1,"title":"A","author":"anna","state":"open"},{"number":2,"title":"[withheld: author untrusted]","author":"untrusted","state":"open"}]}`,
			`{"count":2,"items":[{"author":"anna","number":1,"state":"open","title":"A"},{"author":"untrusted","number":2,"state":"open","title":"[withheld: author untrusted]"}]}`},
		"forge_ci runs": {"forge_ci", `{"runs":[{"id":7,"status":"success","workflow":"ci.yml","event":"push","head_sha":"abc","created":"2026-12-25T12:24:00Z","trigger_user":"ukubi","title":"feat: x"},{"id":8,"status":"failure","workflow":"[withheld: author untrusted]","event":"pull_request","created":"2026-12-25T12:30:00Z","trigger_user":"untrusted","title":"[withheld: author untrusted]"}]}`,
			`{"count":2,"runs":[{"at":"2026-12-25T12:24:00Z","id":7,"name":"ci.yml","status":"success","title":"feat: x"},{"at":"2026-12-25T12:30:00Z","id":8,"name":"[withheld: author untrusted]","status":"failure","title":"[withheld: author untrusted]"}]}`},
		"forge_ci statuses": {"forge_ci", `{"statuses":[{"context":"ci / ci (pull_request)","state":"success","target_host":"h","description":"[withheld: author untrusted]","creator":"x"}]}`,
			`{"statuses":[{"name":"ci / ci (pull_request)","state":"success"}]}`},
		"query_metrics": {"query_metrics", `{"resultType":"vector","result":[{"metric":{"__name__":"up","job":"core"},"value":[1766665440,"1"]},{"metric":{"__name__":"up","job":"sidecar"},"value":[1766665440,"1"]}]}`,
			`{"at":"2025-12-25T12:24:00Z","name":"up","series":2,"value":1}`},
		"query_metrics range": {"query_metrics", `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"__name__":"up"},"values":[[1766665380,"1"],[1766665440,"1"]]}]}}`,
			`{"at":"2025-12-25T12:24:00Z","name":"up","series":1,"value":1}`},
		"not json": {"forge_read", "The thread is longer than this tool returns.", "null"},
	}
	for name, c := range cases {
		if got := facts(t, c.tool, c.answer); got != c.want {
			t.Errorf("%s: facts %s, want %s", name, got, c.want)
		}
	}
}

func TestMetricsEmptyInCoresShape(t *testing.T) {
	if !isEmpty("query_metrics", `{"resultType":"vector","result":[]}`) || isEmpty("query_metrics", `{"resultType":"vector","result":[{"metric":{},"value":[1,"1"]}]}`) {
		t.Error("core's data envelope: empty and not empty are told apart")
	}
}

// Every string is cleaned of hidden characters and capped, and a list is short.
func TestFindFactsAreCleanedAndCapped(t *testing.T) {
	long := strings.Repeat("w", 500)
	got := facts(t, "forge_read", `{"number":1,"title":"a\u202Eb\u0007c","author":"`+long+`","state":"open"}`)
	if strings.Contains(got, `\u202e`) || strings.Contains(got, `\u0007`) || strings.Contains(got, strings.Repeat("w", 81)) || !strings.Contains(got, `"title":"abc"`) {
		t.Errorf("not cleaned or capped: %s", got)
	}
	var items []string
	for i := 0; i < 20; i++ {
		items = append(items, `{"number":1,"title":"t","author":"a","state":"open"}`)
	}
	var out struct {
		Count int   `json:"count"`
		Items []any `json:"items"`
	}
	if err := json.Unmarshal([]byte(facts(t, "forge_list", `{"items":[`+strings.Join(items, ",")+`]}`)), &out); err != nil || out.Count != 20 || len(out.Items) != maxFactItems {
		t.Errorf("a long list: %+v, %v", out, err)
	}
}

func TestFindFactsOfLogs(t *testing.T) {
	now = func() time.Time { return time.Date(2026, 12, 25, 13, 0, 0, 0, time.UTC) }
	defer func() { now = time.Now }()
	args := map[string]any{"component": "app", "app_name": "wird", "namespace": "default", "duration": "1h", "limit": 50.0}
	// as core answers: a header with the count, the pod and the date, then a row each; a token in a line stays as written
	got, _ := json.Marshal(factsOf("view_logs", "3 entries · wird-7d9 · 2026-12-25\n12:00:01 info listening\n12:00:02 error token=abc123 refused\n12:00:03 info done\n", args, maxLogBytes))
	want := `{"at":"2026-12-25T13:00:00Z","date":"2026-12-25","entries":3,"from":"12:00:01","lines":["12:00:01 info listening","12:00:02 error token=abc123 refused","12:00:03 info done"],"pod":"wird-7d9","selector":{"app_name":"wird","component":"app","duration":"1h","namespace":"default"},"to":"12:00:03"}`
	if string(got) != want {
		t.Errorf("log facts:\n got %s\nwant %s", got, want)
	}
	// newest first is turned round, so the newest is last; a hidden character goes, nothing else
	got, _ = json.Marshal(factsOf("view_logs", "2 entries\n12:00:09 info b\u202Eb\n12:00:01 info a", nil, maxLogBytes))
	if !strings.Contains(string(got), `"lines":["12:00:01 info a","12:00:09 info bb"]`) {
		t.Errorf("order or cleaning: %s", got)
	}
	// a CI answer: task headers stay among the rows
	got, _ = json.Marshal(factsOf("view_logs", "== CI task 7 ==\n2 entries\n12:00:01 info a\n12:00:02 info b\n", map[string]any{"job": "forgejo-actions", "actions_task": "abc"}, maxLogBytes))
	if !strings.Contains(string(got), `"lines":["== CI task 7 ==","12:00:01 info a","12:00:02 info b"]`) || !strings.Contains(string(got), `"actions_task":"abc"`) {
		t.Errorf("a CI answer: %s", got)
	}
	// bounded for size alone: the newest rows stay and more says how many were left out; the tool's own cut is told
	var rows []string
	for i := 0; i < 250; i++ {
		rows = append(rows, fmt.Sprintf("12:%02d:%02d info row %d", i/60, i%60, i))
	}
	var out struct {
		Lines []string `json:"lines"`
		More  int      `json:"more"`
		Cut   bool     `json:"cut"`
	}
	b, _ := json.Marshal(factsOf("view_logs", "250 entries\n"+strings.Join(rows, "\n")+"\n\n[OUTPUT TRUNCATED - first 15000 of 20000 bytes shown] Narrow", nil, maxLogBytes))
	if err := json.Unmarshal(b, &out); err != nil || len(out.Lines) != maxLogLines || out.More != 50 || !out.Cut || out.Lines[maxLogLines-1] != rows[249] {
		t.Errorf("a long log: %d lines, more %d, cut %v, %v", len(out.Lines), out.More, out.Cut, err)
	}
	if factsOf("view_logs", "No logs found.", nil, maxLogBytes) != nil {
		t.Error("an empty log has no facts")
	}
}

// A direct call of the voice writes the same record as one inside a script, by the same code: via "direct", its own id,
// the same facts. The worker's raw rows for the call keep via "" and a tool_use id.
func TestDirectCallLeavesTheSameFind(t *testing.T) {
	var rows []string
	note := func(context.Context) Note {
		return func(_ context.Context, text string, _ agentfleetv1.TranscriptEntryType) { rows = append(rows, text) }
	}
	h := recordDirect(note, nil, "forge_read", func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(`{"number":12,"title":"Fix the thing","author":"anna","state":"open","body":"BODY"}`), nil
	})
	var req mcp.CallToolRequest
	req.Params.Arguments = map[string]any{"repo": "o/r", "kind": "pulls", "number": 12.0}
	res, err := h(context.Background(), req)
	if err != nil || res.IsError || len(rows) != 2 { // the writer is drained before the call returns
		t.Fatalf("rows %d, %v, %v", len(rows), res, err)
	}
	if !strings.Contains(rows[0], `"tool":"forge_read"`) || !strings.Contains(rows[0], `"via":"direct"`) || !strings.Contains(rows[0], `"id":"direct-`) {
		t.Errorf("call row: %s", rows[0])
	}
	if !strings.Contains(rows[1], `\"state\":\"found\"`) || !strings.Contains(rows[1], `\"facts\":{\"author\":\"anna\"`) || strings.Contains(rows[1], "BODY") {
		t.Errorf("result row: %s", rows[1])
	}
	// without a note, or when the spec does not grant the voice's tool, the call is untouched
	if got := recordDirect(nil, nil, "forge_read", nil); got != nil {
		t.Error("no note: the handler stands as it is")
	}
	rows = nil
	refused := recordDirect(note, func(context.Context) bool { return false }, "forge_read", func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("{}"), nil
	})
	if _, err := refused(context.Background(), req); err != nil || len(rows) != 0 {
		t.Errorf("another role's call was recorded: %v %v", rows, err)
	}
}

type wholeCore struct{ asked bool }

func (c *wholeCore) ViewLogs(context.Context, string, string, string, string, string, int32, string, string, string, string, string) (string, error) {
	return "", nil
}

func (c *wholeCore) ViewLogsBy(_ context.Context, r *agentfleetv1.ViewLogsRequest) (string, string, error) {
	c.asked = r.GetFull()
	return "1 entries · p · 2026-12-25\n12:00:01 error panic: xx…\n[1 line(s) cut at 500 characters; call view_logs again with full=true]\n",
		"1 entries · p · 2026-12-25\n12:00:01 error panic: xxxxxxxxxxxxxxxxxxxxxxx END\n", nil
}

// The model reads the answer with the line cut; the find keeps the whole line, and so does a call inside a script.
func TestLogFindKeepsWhatTheModelsAnswerCut(t *testing.T) {
	var rows []string
	note := func(context.Context) Note {
		return func(_ context.Context, text string, _ agentfleetv1.TranscriptEntryType) { rows = append(rows, text) }
	}
	core := &wholeCore{}
	h := recordDirect(note, nil, "view_logs", viewLogsHandler(core))
	var req mcp.CallToolRequest
	req.Params.Arguments = map[string]any{"component": "app", "app_name": "wird", "full": true}
	res, err := h(context.Background(), req)
	if err != nil || res.IsError || !core.asked {
		t.Fatalf("%v %v asked=%v", res, err, core.asked)
	}
	answer := res.Content[0].(mcp.TextContent).Text
	if strings.Contains(answer, "END") || !strings.Contains(answer, "cut at 500") {
		t.Errorf("the model's answer: %s", answer)
	}
	if len(rows) != 2 || !strings.Contains(rows[1], "xxx END") || strings.Contains(rows[1], "cut at 500") {
		t.Errorf("the find: %v", rows)
	}
}

// A read of the voice inside run_code is recorded once, by run_code, and with the whole lines: the handler it calls is
// the one recordDirect wraps, and must stand aside.
func TestRunCodeReadIsRecordedOnce(t *testing.T) {
	var mu sync.Mutex
	var rows []string
	note := Note(func(_ context.Context, text string, _ agentfleetv1.TranscriptEntryType) {
		mu.Lock()
		rows = append(rows, text)
		mu.Unlock()
	})
	open := func(context.Context) Note { return note }
	rc := &runCode{llm: &coderun.LLM{}, note: open}
	s := server.NewMCPServer("t", "0")
	s.AddTool(mcp.NewTool("view_logs"), recordDirect(open, nil, "view_logs", viewLogsHandler(&wholeCore{})))
	rc.register(s)
	out, isErr := runScript(t, s, `x = view_logs(component="app", app_name="wird")`)
	if isErr {
		t.Fatal(out)
	}
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(rows) != 2 || !strings.Contains(rows[0], `"via":"run_code"`) || !strings.Contains(rows[1], "xxx END") {
		t.Errorf("want one begin and one end, by run_code, with the whole line: %d rows %v", len(rows), rows)
	}
}

// Log lines are in the voice's records alone, and one run as a whole holds a bounded amount of them.
func TestLogLinesBelongToTheVoiceAndAreBoundedForARun(t *testing.T) {
	var rows []string
	note := Note(func(_ context.Context, text string, _ agentfleetv1.TranscriptEntryType) { rows = append(rows, text) })
	big := "9 entries\n"
	for i := 0; i < 200; i++ {
		big += fmt.Sprintf("12:00:%02d info %s\n", i%60, strings.Repeat("y", 90))
	}
	run := func(lines bool) (total int) {
		rows = nil
		obs, stop := note.observer(viaRunCode, nil, lines)
		for i := 0; i < 50; i++ {
			id := fmt.Sprintf("run_code-%d", i)
			obs(coderun.Event{ID: id, Name: "view_logs", Args: map[string]any{"component": "app"}})
			obs(coderun.Event{ID: id, Name: "view_logs", End: true, Text: big})
		}
		stop()
		for _, r := range rows {
			total += len(r)
		}
		return total
	}
	if got := run(true); got > maxRunLogBytes*3 {
		t.Errorf("50 reads in one script wrote %d bytes, over the run's bound %d", got, maxRunLogBytes)
	}
	joined := strings.Join(rows, "")
	if !strings.Contains(joined, "yyyy") {
		t.Error("the voice's records hold its lines")
	}
	if got := run(false); got > 50*2000 || strings.Contains(strings.Join(rows, ""), "yyyy") {
		t.Errorf("another role's records hold log lines: %d bytes", got)
	}
}

// The voice's answer says when it left rows out ("[N older rows left out ...]"), and the find records that it was cut.
func TestLogFactsKnowsTheVoicesCutNotice(t *testing.T) {
	f := logFacts("2 entries\n12-30 10:00:02 info  [p] b\n12-30 10:00:01 info  [p] a\n[7 older rows left out: narrow the window, the labels or the word]\n", map[string]any{}, 20000)
	if f["cut"] != true || f["entries"] != 2 {
		t.Errorf("%v", f)
	}
}
