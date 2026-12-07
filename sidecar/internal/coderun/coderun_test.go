package coderun

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func exec(t *testing.T, src string, fs ...Func) (string, bool) {
	t.Helper()
	return Run(context.Background(), src, fs, nil)
}

func TestLoopIsStopped(t *testing.T) {
	out, isErr := exec(t, "while True:\n    pass\n")
	if !isErr || !strings.Contains(out, "too many steps") {
		t.Fatalf("want step limit, got %q", out)
	}
}

func TestWallTimeStopsSlowInnerCall(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	slow := Func{Name: "slow", Call: func(ctx context.Context, _ map[string]any) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}}
	out, isErr := Run(ctx, "slow()\n", []Func{slow}, nil)
	if !isErr || !strings.Contains(out, "error:") {
		t.Fatalf("got %q", out)
	}
}

func TestNoLoadNoOpen(t *testing.T) {
	for _, src := range []string{`load("x.star", "y")`, `open("/etc/passwd")`, `print(os)`} {
		if out, isErr := exec(t, src); !isErr {
			t.Errorf("%s: expected an error, got %q", src, out)
		}
	}
}

func TestInnerCallCap(t *testing.T) {
	n := 0
	f := Func{Name: "ping", Call: func(context.Context, map[string]any) (string, error) { n++; return `{"ok":true}`, nil }}
	out, isErr := exec(t, "for i in range(100):\n    ping()\n", f)
	if !isErr || !strings.Contains(out, "inner call budget") || n != MaxInnerCalls {
		t.Fatalf("n=%d out=%q", n, out)
	}
}

func TestOutputCapPerWrite(t *testing.T) {
	out, _ := exec(t, `print("x" * 100000)`+"\n"+`print("after")`)
	body := out[:strings.Index(out, "[run:")]
	if len(body) > MaxOutput+len("[output truncated]\n") || !strings.Contains(body, "[output truncated]") || strings.Contains(body, "after") {
		t.Fatalf("body len %d: %.80q", len(body), body)
	}
}

func TestResultEncoded(t *testing.T) {
	out, isErr := exec(t, `result = {"b": [1, 2.5, None], "a": "s"}`)
	if isErr || !strings.Contains(out, `result = {"a":"s","b":[1,2.5,null]}`) {
		t.Fatalf("got %q", out)
	}
	if !strings.Contains(out, "[run:") {
		t.Fatalf("no counters line: %q", out)
	}
}

func TestInnerKwargsAndJSONResult(t *testing.T) {
	var got map[string]any
	f := Func{Name: "tool", Call: func(_ context.Context, a map[string]any) (string, error) {
		got = a
		return `{"rows":[{"n":1},{"n":2}]}`, nil
	}}
	out, isErr := exec(t, `r = tool(query="up", step_seconds=15)`+"\nresult = len(r['rows'])\n", f)
	if isErr || !strings.Contains(out, "result = 2") || got["query"] != "up" || got["step_seconds"] != int64(15) {
		t.Fatalf("got %v %q", got, out)
	}
	if _, isErr = exec(t, `tool("positional")`, f); !isErr {
		t.Fatal("positional args must be refused")
	}
}

func TestInnerTextResultIsString(t *testing.T) {
	f := Func{Name: "logs", Call: func(context.Context, map[string]any) (string, error) { return "plain lines", nil }}
	if out, _ := exec(t, "result = logs()", f); !strings.Contains(out, `result = "plain lines"`) {
		t.Fatal(out)
	}
}

func TestLLMQuery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"content":[{"type":"text","text":"summary"}],"usage":{"output_tokens":7}}`)
	}))
	defer srv.Close()
	key := filepath.Join(t.TempDir(), "key")
	llm := &LLM{BaseURL: srv.URL, Model: "m", KeyFile: key}

	if out, isErr := Run(context.Background(), `llm_query("hi")`, nil, llm); !isErr || !strings.Contains(out, "llm_query") {
		t.Fatalf("no key: llm_query must be undefined, got %q", out)
	}
	_ = os.WriteFile(key, []byte("k\n"), 0o600)
	out, isErr := Run(context.Background(), `result = llm_query("hi", data=[1])`, nil, llm)
	if isErr || !strings.Contains(out, `result = "summary"`) || !strings.Contains(out, "7 llm tokens") {
		t.Fatalf("got %q", out)
	}
	out, isErr = Run(context.Background(), "for i in range(11):\n    llm_query('x', max_tokens=10)\n", nil, llm)
	if !isErr || !strings.Contains(out, "llm_query budget") {
		t.Fatalf("got %q", out)
	}
	out, isErr = Run(context.Background(), "llm_query('x', max_tokens=20001)\n", nil, llm)
	if !isErr || !strings.Contains(out, "token budget") {
		t.Fatalf("got %q", out)
	}
}

func TestMetrics(t *testing.T) {
	f := Func{Name: "ping", Call: func(context.Context, map[string]any) (string, error) { return "1", nil }}
	exec(t, "ping()", f)
	var b strings.Builder
	WriteMetrics(&b)
	for _, want := range []string{`sidecar_code_runs_total{outcome="ok"}`, `sidecar_code_inner_calls_total{tool="ping"}`, "sidecar_code_llm_tokens_total"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %s in\n%s", want, b.String())
		}
	}
}
