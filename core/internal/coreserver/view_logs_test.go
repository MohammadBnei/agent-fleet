package coreserver

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/MohammadBnei/agent-fleet/core/internal/lokiclient"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// mockLokiClient is a test double for lokiclient.Client
type mockLokiClient struct {
	queryFunc func(ctx context.Context, req lokiclient.QueryRequest) ([]lokiclient.LogEntry, error)
	// labelsFunc answers Labels: name "" asks for label names.
	labelsFunc func(name string, labels map[string]string) []string
	// labelsFail makes Labels fail for this label name ("-" for the names of labels, "*" for any).
	labelsFail string
}

func (m *mockLokiClient) Labels(ctx context.Context, name string, labels map[string]string, _, _ time.Time) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.labelsFail != "" && (m.labelsFail == "*" || m.labelsFail == name || (m.labelsFail == "-" && name == "")) {
		return nil, errors.New("loki is down")
	}
	if m.labelsFunc != nil {
		return m.labelsFunc(name, labels), nil
	}
	return nil, nil
}

func (m *mockLokiClient) Query(ctx context.Context, req lokiclient.QueryRequest) ([]lokiclient.LogEntry, error) {
	if m.queryFunc != nil {
		return m.queryFunc(ctx, req)
	}
	return nil, nil
}

func TestViewLogs(t *testing.T) {
	now := time.Now()
	start := now.Add(-1 * time.Hour)

	tests := []struct {
		name        string
		request     *agentfleetv1.ViewLogsRequest
		mockLogs    []lokiclient.LogEntry
		wantErr     bool
		checkOutput func(t *testing.T, output string)
	}{
		{
			name: "successful query with duration",
			request: &agentfleetv1.ViewLogsRequest{
				Component: "worker",
				Namespace: "agent-fleet",
				Level:     "error",
				Duration:  "1h",
				Limit:     50,
			},
			mockLogs: []lokiclient.LogEntry{
				{
					Timestamp: now.Add(-5 * time.Minute),
					Level:     "error",
					Msg:       "test error message",
					Component: "worker",
					PodName:   "worker-abc-123",
					Namespace: "agent-fleet",
				},
				{
					Timestamp: now.Add(-10 * time.Minute),
					Level:     "error",
					Msg:       "another error",
					Component: "worker",
					PodName:   "worker-abc-123",
					Namespace: "agent-fleet",
				},
			},
			wantErr: false,
			checkOutput: func(t *testing.T, output string) {
				if !strings.Contains(output, "test error message") {
					t.Error("output should contain 'test error message'")
				}
				if !strings.Contains(output, "another error") {
					t.Error("output should contain 'another error'")
				}
				if !strings.Contains(output, "worker-abc-123") {
					t.Error("output should contain pod name")
				}
			},
		},
		{
			name: "explicit start and end timestamps",
			request: &agentfleetv1.ViewLogsRequest{
				Component: "sidecar",
				StartTime: start.Format(time.RFC3339),
				EndTime:   now.Format(time.RFC3339),
				Limit:     100,
			},
			mockLogs: []lokiclient.LogEntry{
				{
					Timestamp: start.Add(30 * time.Minute),
					Level:     "info",
					Msg:       "specific timerange log",
					Component: "sidecar",
					PodName:   "worker-xyz",
					Namespace: "agent-fleet",
				},
			},
			wantErr: false,
			checkOutput: func(t *testing.T, output string) {
				if !strings.Contains(output, "specific timerange log") {
					t.Error("output should contain log from specific timerange")
				}
			},
		},
		{
			name: "invalid start timestamp",
			request: &agentfleetv1.ViewLogsRequest{
				Component: "worker",
				StartTime: "not-a-timestamp",
			},
			wantErr: true,
		},
		{
			name: "invalid end timestamp",
			request: &agentfleetv1.ViewLogsRequest{
				Component: "worker",
				EndTime:   "invalid",
			},
			wantErr: true,
		},
		{
			name: "empty result",
			request: &agentfleetv1.ViewLogsRequest{
				Component: "core",
				Duration:  "30m",
			},
			mockLogs: []lokiclient.LogEntry{},
			wantErr:  false,
			checkOutput: func(t *testing.T, output string) {
				if !strings.Contains(output, "No logs found") {
					t.Error("output should indicate no logs found")
				}
			},
		},
		{
			name: "missing component",
			request: &agentfleetv1.ViewLogsRequest{
				Duration: "1h",
			},
			wantErr: true,
		},
		{
			name: "deployed app logs",
			request: &agentfleetv1.ViewLogsRequest{
				Component: "app",
				AppName:   "dream-analyst",
				Namespace: "default",
				Duration:  "1h",
			},
			mockLogs: []lokiclient.LogEntry{
				{
					Timestamp: now,
					Level:     "info",
					Msg:       "app started",
					Component: "app",
					PodName:   "dream-analyst-xyz",
					Namespace: "default",
				},
			},
			wantErr: false,
			checkOutput: func(t *testing.T, output string) {
				if !strings.Contains(output, "app started") {
					t.Error("output should contain app log message")
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockLokiClient{
				queryFunc: func(ctx context.Context, req lokiclient.QueryRequest) ([]lokiclient.LogEntry, error) {
					// Verify query request parameters
					if tt.request.GetComponent() != "" && req.Component != tt.request.GetComponent() {
						t.Errorf("wrong component: got %s, want %s", req.Component, tt.request.GetComponent())
					}
					if tt.request.GetNamespace() != "" && req.Namespace != tt.request.GetNamespace() {
						t.Errorf("wrong namespace: got %s, want %s", req.Namespace, tt.request.GetNamespace())
					}
					return tt.mockLogs, nil
				},
			}

			s := &Server{loki: mock}

			resp, err := s.ViewLogs(context.Background(), tt.request)

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if tt.checkOutput != nil {
				tt.checkOutput(t, resp.LogsText)
			}
		})
	}
}

// A duration is read or refused, never replaced by another range: days work, and an unreadable one is an error.
func TestReadDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{"": time.Hour, "1h": time.Hour, "30m": 30 * time.Minute, "36h": 36 * time.Hour, "7d": 7 * 24 * time.Hour} {
		if got, err := readDuration(in); err != nil || got != want {
			t.Errorf("readDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"invalid", "-1h", "0d", "7days", "1.5d", "99999d"} {
		if got, err := readDuration(in); err == nil {
			t.Errorf("readDuration(%q) = %v, want an error", in, got)
		}
	}
}

func TestFormatLogsForAgent(t *testing.T) {
	at := func(s string) time.Time {
		ts, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return ts
	}

	t.Run("single pod, single day: no per-row pod or date", func(t *testing.T) {
		got := formatLogsForAgent([]lokiclient.LogEntry{
			{Timestamp: at("2026-08-11T22:16:42Z"), Level: "INFO", Msg: "execmcp listening", PodName: "e2e-41b11fd47642"},
			{Timestamp: at("2026-08-11T22:16:44Z"), Msg: "  ", PodName: "e2e-41b11fd47642"},
			{Timestamp: at("2026-08-11T22:16:44Z"), Level: "info", Msg: "Listening on http://localhost:8931", PodName: "e2e-41b11fd47642"},
		})
		want := "2 entries · e2e-41b11fd47642 · 2026-08-11\n" +
			"22:16:42 info  execmcp listening\n" +
			"22:16:44 info  Listening on http://localhost:8931\n"
		if got != want {
			t.Errorf("got:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("multiple pods across days: both carried per row", func(t *testing.T) {
		got := formatLogsForAgent([]lokiclient.LogEntry{
			{Timestamp: at("2026-08-11T22:16:42Z"), Level: "info", Msg: "a", PodName: "worker-1"},
			{Timestamp: at("2026-08-12T01:02:03Z"), Level: "error", Msg: "b", PodName: "worker-2"},
		})
		want := "2 entries\n" +
			"08-11 22:16:42 info  a [worker-1]\n" +
			"08-12 01:02:03 error b [worker-2]\n"
		if got != want {
			t.Errorf("got:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("nothing but blank messages reads as empty", func(t *testing.T) {
		if got := formatLogsForAgent([]lokiclient.LogEntry{{Msg: "\n"}}); got != "No logs found." {
			t.Errorf("got %q", got)
		}
	})
}

// A line was cut at 80 characters: an error or a stack trace came out a stump. It is cut at 500 now, the answer says when
// it cut, whole lines are one call away (full), and a record gets the whole lines in FullText.
func TestFormatLogsKeepsLongLines(t *testing.T) {
	at := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	long := "panic: " + strings.Repeat("x", 600) + " END"
	es := []lokiclient.LogEntry{{Timestamp: at, Level: "error", Msg: long, PodName: "p"}, {Timestamp: at, Level: "info", Msg: "short", PodName: "p"}}
	got := formatLogsForAgent(es)
	if strings.Contains(got, "END") || !strings.Contains(got, strings.Repeat("x", 400)) || !strings.Contains(got, "…") ||
		!strings.Contains(got, "[1 line(s) cut at 500 characters; call view_logs again with full=true") {
		t.Errorf("model text:\n%s", got)
	}
	whole, cut := formatLogs(es, wholeLineMax)
	if cut != 0 || !strings.Contains(whole, "xxx END") || strings.Contains(whole, "[") {
		t.Errorf("whole text: cut %d%s", cut, whole)
	}
	// a short line is untouched and says nothing; a cut is on a rune boundary
	if got := formatLogsForAgent(es[1:]); strings.Contains(got, "cut") {
		t.Errorf("nothing was cut: %s", got)
	}
	u := []lokiclient.LogEntry{{Timestamp: at, Msg: strings.Repeat("é", 600)}}
	if got, _ := formatLogs(u, 500); !utf8.ValidString(got) {
		t.Error("cut inside a character")
	}
	// capWhole keeps rows whole
	big := strings.Repeat("row\n", maxWholeText)
	if c := capWhole(big); len(c) > maxWholeText+40 || !strings.HasSuffix(c, "[more rows left out]\n") {
		t.Errorf("capWhole: %d", len(c))
	}
}

// The notice is true and first; a read of whole lines is bounded as a whole.
func TestViewLogsTextNoticeAndBound(t *testing.T) {
	at := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	long := func(n int) lokiclient.LogEntry {
		return lokiclient.LogEntry{Timestamp: at, Level: "info", Msg: strings.Repeat("z", n)}
	}
	short := lokiclient.LogEntry{Timestamp: at, Level: "info", Msg: "ok"}
	// two CI tasks, one line cut in the second: the notice counts it, says so first, and the first task is clean
	text, whole := viewLogsText([]logBlock{
		{head: "== CI task 1 ==\n", tail: "\n", entries: []lokiclient.LogEntry{short}},
		{head: "== CI task 2 ==\n", tail: "\n", entries: []lokiclient.LogEntry{short, long(900)}},
	}, false)
	if !strings.HasPrefix(text, "[1 line(s) cut at 500 characters") || strings.Count(text, "line(s) cut") != 1 || !strings.Contains(whole, strings.Repeat("z", 900)) {
		t.Errorf("one cut line: \n%.200s", text)
	}
	// nothing cut: no notice and no twin
	if text, whole := viewLogsText([]logBlock{{head: "== CI task 1 ==\n", tail: "\n", entries: []lokiclient.LogEntry{short}}}, false); strings.Contains(text, "cut") || whole != "" {
		t.Errorf("nothing was cut: %q %q", text, whole)
	}
	// two cut lines in two blocks are two
	if text, _ := viewLogsText([]logBlock{{entries: []lokiclient.LogEntry{long(600)}}, {entries: []lokiclient.LogEntry{long(600)}}}, false); !strings.HasPrefix(text, "[2 line(s) cut") {
		t.Errorf("two cut lines: %.80s", text)
	}
	// whole lines for a thousand rows of 3000 characters stay under the bound (gRPC carries 4 MiB), the notice kept first
	var many []lokiclient.LogEntry
	for i := 0; i < 1000; i++ {
		many = append(many, long(3000))
	}
	full, _ := viewLogsText([]logBlock{{entries: many}}, true)
	if len(full) > maxWholeText+100 {
		t.Errorf("full=true answered %d bytes", len(full))
	}
	text, whole = viewLogsText([]logBlock{{entries: many}}, false)
	if len(text) > maxWholeText+100 || len(whole) > maxWholeText+100 || !strings.HasPrefix(text, "[1000 line(s) cut at 500") {
		t.Errorf("default read: text %d, twin %d, %.40s", len(text), len(whole), text)
	}
}
