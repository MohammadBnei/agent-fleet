package mcpserver

import (
	"encoding/json"
	"strings"
	"testing"
)

func facts(t *testing.T, tool, answer string) string {
	t.Helper()
	b, err := json.Marshal(factsOf(tool, answer))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// What a find says, from the answers the tools really give: titles, authors, states, names and times; never a body, a
// comment or a log line; a withheld title stays the forge's own marker.
func TestFindFacts(t *testing.T) {
	cases := map[string]struct{ tool, answer, want string }{
		"forge_read": {"forge_read", `{"number":12,"title":"Fix the thing","author":"anna","state":"open","labels":["x"],"body":"BODY","comments":[{"author":"ben","body":"COMMENT"}]}`,
			`{"author":"anna","number":12,"state":"open","title":"Fix the thing"}`},
		"forge_read untrusted": {"forge_read", `{"number":13,"title":"[withheld: author untrusted]","author":"untrusted","state":"open","body":"[withheld: author untrusted]"}`,
			`{"author":"untrusted","number":13,"state":"open","title":"[withheld: author untrusted]"}`},
		"forge_list": {"forge_list", `{"items":[{"number":1,"title":"A","author":"anna","state":"open"},{"number":2,"title":"[withheld: author untrusted]","author":"untrusted","state":"open"}]}`,
			`{"count":2,"items":[{"author":"anna","number":1,"state":"open","title":"A"},{"author":"untrusted","number":2,"state":"open","title":"[withheld: author untrusted]"}]}`},
		"forge_ci runs": {"forge_ci", `{"runs":[{"id":7,"status":"success","workflow":"ci.yml","event":"push","head_sha":"abc","created":"2026-12-25T12:24:00Z","trigger_user":"ukubi","title":"feat: x"},{"id":8,"status":"failure","workflow":"[withheld: author untrusted]","event":"pull_request","created":"2026-12-25T12:30:00Z","trigger_user":"untrusted","title":"[withheld: author untrusted]"}]}`,
			`{"count":2,"runs":[{"at":"2026-12-25T12:24:00Z","id":7,"name":"ci.yml","status":"success","title":"feat: x"},{"at":"2026-12-25T12:30:00Z","id":8,"name":"[withheld: author untrusted]","status":"failure","title":"[withheld: author untrusted]"}]}`},
		"forge_ci statuses": {"forge_ci", `{"statuses":[{"context":"ci / ci (pull_request)","state":"success","target_host":"h","description":"[withheld: author untrusted]","creator":"x"}]}`,
			`{"statuses":[{"name":"ci / ci (pull_request)","state":"success"}]}`},
		"query_metrics": {"query_metrics", `{"resultType":"vector","result":[{"metric":{"__name__":"up","job":"core"},"value":[1766665440,"1"]},{"metric":{"__name__":"up","job":"sidecar"},"value":[1766665440,"1"]}]}`,
			`{"at":"2025-12-25T12:24:00Z","name":"up","series":2}`},
		"query_metrics range": {"query_metrics", `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"__name__":"up"},"values":[[1766665380,"1"],[1766665440,"1"]]}]}}`,
			`{"at":"2025-12-25T12:24:00Z","name":"up","series":1}`},
		"view_logs": {"view_logs", "== CI task 7 ==\nline one with a secret token=abc", "null"},
		"not json":  {"forge_read", "The thread is longer than this tool returns.", "null"},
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
