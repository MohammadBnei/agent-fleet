package coderun

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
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

func TestCyclicValuesAreErrorsNotCrashes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"content":[],"usage":{}}`)
	}))
	defer srv.Close()
	key := filepath.Join(t.TempDir(), "key")
	_ = os.WriteFile(key, []byte("k"), 0o600)
	llm := &LLM{BaseURL: srv.URL, Model: "m", KeyFile: key}
	f := Func{Name: "tool", Call: func(context.Context, map[string]any) (string, error) { return "1", nil }}
	pre := "a = []\na.append(a)\nd = {}\nd['d'] = d\n"
	for _, c := range []string{"result = a", "result = d", "json_encode(a)", "llm_query('x', a)", "tool(x=a)"} {
		out, isErr := Run(context.Background(), pre+c, []Func{f}, llm)
		if !isErr || !strings.Contains(out, "cyclic") {
			t.Errorf("%s: got %q", c, out)
		}
	}
	// shared, not cyclic, is fine; so is deep-but-bounded nesting; too deep is an error
	if out, isErr := Run(context.Background(), "x = [1]\nresult = [x, x]", nil, nil); isErr || !strings.Contains(out, "[[1],[1]]") {
		t.Fatalf("shared: %q", out)
	}
	deep := "v = []\nfor i in range(500):\n    v = [v]\nresult = v"
	if out, isErr := Run(context.Background(), deep, nil, nil); !isErr || !strings.Contains(out, "nested deeper") {
		t.Fatalf("deep: %q", out)
	}
}

func TestHeapWatchdog(t *testing.T) {
	src := "x = []\nfor i in range(100):\n    x.append('ab' * (1 << 23))\n"
	out, isErr := Run(context.Background(), src, nil, nil)
	if !isErr || !strings.Contains(out, "memory limit") {
		t.Fatalf("got %.300q", out)
	}
}

func TestLLMInputCapAndBudgetOrder(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = fmt.Fprint(w, `{"content":[{"type":"text","text":"ok"}],"usage":{"output_tokens":1}}`)
	}))
	defer srv.Close()
	key := filepath.Join(t.TempDir(), "key")
	_ = os.WriteFile(key, []byte("k"), 0o600)
	llm := &LLM{BaseURL: srv.URL, Model: "m", KeyFile: key}
	out, isErr := Run(context.Background(), "llm_query('x' * 300000)", nil, llm)
	if !isErr || !strings.Contains(out, "byte limit") || calls != 0 || !strings.Contains(out, " 0 llm calls") {
		t.Fatalf("calls=%d out=%q", calls, out)
	}
}

func TestBigIntsFromToolJSON(t *testing.T) {
	f := Func{Name: "t", Call: func(context.Context, map[string]any) (string, error) {
		return `{"big":123456789012345678901234567890,"f":1.5,"n":3}`, nil
	}}
	out, isErr := exec(t, "r = t()\nresult = [r['big'] > 1, r['f'], r['n']]", f)
	if isErr || !strings.Contains(out, "[true,1.5,3]") {
		t.Fatal(out)
	}
	if out, _ = exec(t, "result = t()['big']", f); !strings.Contains(out, `"123456789012345678901234567890"`) {
		t.Fatal(out)
	}
}

func TestOperatorCap(t *testing.T) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for _, src := range []string{
		`x = "ab" * (1 << 28)`,
		`x = (1 << 28) * "ab"`,
		`x = [0] * (1 << 26)`,
		`x = (0,) * (1 << 26)`,
		`x = b"ab" * (1 << 40)`,
		"x = 'ab' * 1000\nfor i in range(100):\n    x = x + x",
		"x = 'ab' * 1000\nfor i in range(100):\n    x += x",
		"x = [0] * 1000\nfor i in range(100):\n    x = x + x",
		"x = 'ab'\nfor i in range(100):\n    x *= 2",
		"d = {'k': 'ab' * 1000}\nfor i in range(100):\n    d['k'] += d['k']",
	} {
		out, isErr := exec(t, src)
		if !isErr || !strings.Contains(out, "too large") {
			t.Errorf("%s: got %.200q", src, out)
		}
	}
	runtime.ReadMemStats(&after)
	if after.TotalAlloc-before.TotalAlloc > 200<<20 {
		t.Errorf("allocated %d MB building refused values", (after.TotalAlloc-before.TotalAlloc)>>20)
	}
}

func TestOperatorsStillWork(t *testing.T) {
	out, isErr := exec(t, `
a = 2 * 3 + 4
s = "ab" * 3 + "c"
l = [1] * 2 + [3]
t = (1,) + (2,)
s += "!"
l += [9]
b = l
b += [10]
n = 5
n *= 3
n += 1
d = {"k": [1]}
d["k"] += [2]
f = lambda x: x * 2 + 1
c = [i * 2 + 1 for i in range(3) if i + 1 > 1]
def g(x, y=1 + 1):
    return x * y + 1
result = [a, s, l, t, n, d, f(3), c, g(4), 2.5 * 2, "x" * 0, [] * 5, "a" * -3]
`)
	want := `result = [10,"abababc!",[1,1,3,9,10],[1,2],16,{"k":[1,2]},7,[3,5],9,5,"",[],""]`
	if isErr || !strings.Contains(out, want) {
		t.Fatalf("got %q", out)
	}
}

func TestOperatorErrorsKeepPosition(t *testing.T) {
	out, isErr := exec(t, "x = 1\ny = 'a' * (1 << 28)\n")
	if !isErr || !strings.Contains(out, "run_code.star:2:") {
		t.Fatalf("got %q", out)
	}
	if out, isErr = exec(t, "x = [1]\nx[0] += 1\nf = [0]\nf[len(x) - 1] += 1\n"); !isErr || !strings.Contains(out, "plain target") {
		t.Fatalf("got %q", out)
	}
}
