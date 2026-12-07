package coderun

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
)

// The sidecar has no metrics library; these are three counters in Prometheus
// text format, served by WriteMetrics.
type counter struct {
	mu sync.Mutex
	m  map[string]int
}

func (c *counter) add(k string, n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]int{}
	}
	c.m[k] += n
}
func (c *counter) inc(k string) { c.add(k, 1) }

type total struct{ counter }

func (t *total) add(n int) { t.counter.add("", n) }

var (
	runs       counter
	innerCalls counter
	llmTokens  total
)

func (c *counter) write(w *strings.Builder, name, label string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	keys := make([]string, 0, len(c.m))
	for k := range c.m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if label == "" {
			fmt.Fprintf(w, "%s %d\n", name, c.m[k])
		} else {
			fmt.Fprintf(w, "%s{%s=%q} %d\n", name, label, k, c.m[k])
		}
	}
}

// WriteMetrics writes the code-mode counters in Prometheus text format.
func WriteMetrics(out io.Writer) {
	var w strings.Builder
	fmt.Fprintln(&w, "# TYPE sidecar_code_runs_total counter")
	runs.write(&w, "sidecar_code_runs_total", "outcome")
	fmt.Fprintln(&w, "# TYPE sidecar_code_inner_calls_total counter")
	innerCalls.write(&w, "sidecar_code_inner_calls_total", "tool")
	fmt.Fprintln(&w, "# TYPE sidecar_code_llm_tokens_total counter")
	llmTokens.write(&w, "sidecar_code_llm_tokens_total", "")
	_, _ = io.WriteString(out, w.String())
}
