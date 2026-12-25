package dashboard

import (
	"strings"
	"testing"

	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
)

// The voice's row is stored with AB, every other row with the fleet tier's BC.
func TestRowTrustSet(t *testing.T) {
	if got := rowTrustSet("voice"); got != "AB" {
		t.Errorf("voice: %q", got)
	}
	for _, r := range []string{"dev", "reviewer", "ops"} {
		if got := rowTrustSet(r); got != sessions.TrustFor(sessions.TierFleet) {
			t.Errorf("%s: %q", r, got)
		}
	}
}

// A started row keeps the set it was made with, so a role changed to or from the voice is refused at the next Start.
func TestCheckRowTrust(t *testing.T) {
	for stored, role := range map[string]string{"BC": "dev", "AB": "voice"} {
		if err := checkRowTrust(stored, role); err != nil {
			t.Errorf("%s with %s: %v", role, stored, err)
		}
	}
	for stored, role := range map[string]string{"BC": "voice", "AB": "dev"} {
		if err := checkRowTrust(stored, role); err == nil || !strings.Contains(err.Error(), "archive") {
			t.Errorf("%s with %s passed or does not say what to do: %v", role, stored, err)
		}
	}
}
