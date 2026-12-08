package localapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MohammadBnei/agent-fleet/sidecar/internal/coderun"
)

// The worker's side of a forwarded built-in, over the real routes: poll, run, answer.
func TestScriptCallsRoundTrip(t *testing.T) {
	srv := httptest.NewServer(New(nil))
	defer srv.Close()

	type out struct {
		text string
		err  error
	}
	done := make(chan out, 1)
	go func() {
		text, err := coderun.Worker.Do(context.Background(), coderun.Call{Tool: "Bash", Input: map[string]any{"command": "ls"}})
		done <- out{text, err}
	}()

	resp, err := http.Get(srv.URL + "/script-calls")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("poll: %v %v", resp, err)
	}
	var c coderun.Call
	_ = json.NewDecoder(resp.Body).Decode(&c)
	_ = resp.Body.Close()
	if c.Tool != "Bash" || c.Input["command"] != "ls" || c.ID == "" {
		t.Fatalf("call %+v", c)
	}
	resp, err = http.Post(srv.URL+"/script-calls/"+c.ID, "application/json", strings.NewReader(`{"text":"a\nb"}`))
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("answer: %v %v", resp, err)
	}
	if o := <-done; o.err != nil || o.text != "a\nb" {
		t.Fatalf("got %+v", o)
	}
	// an answer nobody waits for
	resp, _ = http.Post(srv.URL+"/script-calls/"+c.ID, "application/json", strings.NewReader(`{}`))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("stale answer: %d", resp.StatusCode)
	}
}

func TestScriptCallsPollEmpty(t *testing.T) {
	old := scriptPollWait
	scriptPollWait = 50 * time.Millisecond
	defer func() { scriptPollWait = old }()
	srv := httptest.NewServer(New(nil))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/script-calls")
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("empty poll: %v %v", resp, err)
	}
}
