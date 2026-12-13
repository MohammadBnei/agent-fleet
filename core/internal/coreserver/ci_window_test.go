package coreserver

import (
	"strings"
	"testing"
	"time"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

func TestCIWindow(t *testing.T) {
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return t0.Add(d).Format(time.RFC3339) }
	run := func(user, created, s string) *agentfleetv1.ForgeCIRun {
		return &agentfleetv1.ForgeCIRun{HeadSha: s, TriggerUser: user, Created: created}
	}
	far := t0.Add(-100 * time.Hour)

	// The window is clamped to the run's lifetime, both ways.
	runs := []*agentfleetv1.ForgeCIRun{run("ukubi-fleet", at(0), sha), run("ukubi-fleet", at(time.Hour), sha)}
	s, e, err := ciWindow(runs, sha, far, t0.Add(1000*time.Hour))
	if err != nil || !s.Equal(t0) || !e.Equal(t0.Add(time.Hour+ciJobTimeout)) {
		t.Fatalf("clamp: %v %v %v", s, e, err)
	}
	// A narrower request stays as asked.
	s, e, _ = ciWindow(runs, sha, t0.Add(time.Minute), t0.Add(2*time.Minute))
	if !s.Equal(t0.Add(time.Minute)) || !e.Equal(t0.Add(2*time.Minute)) {
		t.Fatalf("narrow: %v %v", s, e)
	}
	// An untrusted run inside the window, or started up to one job timeout before it, is refused; one outside is not.
	inside := append([]*agentfleetv1.ForgeCIRun{run("untrusted", at(2*time.Hour), "other")}, runs...)
	if _, _, err := ciWindow(inside, sha, far, t0); err == nil || !strings.Contains(err.Error(), "untrusted run was created") {
		t.Fatalf("fork run inside the window: %v", err)
	}
	before := append([]*agentfleetv1.ForgeCIRun{run("untrusted", at(-time.Hour), "other")}, runs...)
	if _, _, err := ciWindow(before, sha, far, t0); err == nil {
		t.Fatal("fork run started just before the window and still live: no error")
	}
	outside := append([]*agentfleetv1.ForgeCIRun{run("untrusted", at(-ciJobTimeout-time.Hour), "other"), run("untrusted", at(20*time.Hour), "other")}, runs...)
	if _, _, err := ciWindow(outside, sha, far, t0); err != nil {
		t.Fatalf("fork run outside the window: %v", err)
	}
	// An untrusted run at the sha, an unreadable time and an unknown sha are refused.
	for name, rs := range map[string][]*agentfleetv1.ForgeCIRun{
		"untrusted at sha": {run("untrusted", at(0), sha)},
		"bad created":      {run("ukubi-fleet", "soon", sha)},
		"unknown sha":      {run("ukubi-fleet", at(0), "other")},
	} {
		if _, _, err := ciWindow(rs, sha, far, t0); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
