package dispatch

import (
	"strings"
	"testing"
)

// docs/adr/0091 §4: an alert session starts read-only, so its first message does not tell it to open a PR before the
// owner's raise: it investigates, proposes a plan and waits for the approval.
func TestDescribeAlert_ReadOnlyThenWait(t *testing.T) {
	got := describeAlert(map[string]string{"alertname": "Down"}, nil)
	if strings.Contains(strings.ToLower(got), "open a pr for") {
		t.Errorf("tells the session to open a PR before approval: %q", got)
	}
	for _, want := range []string{"read-only", "no cluster access", "propose a plan", "wait"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q: %q", want, got)
		}
	}
}
