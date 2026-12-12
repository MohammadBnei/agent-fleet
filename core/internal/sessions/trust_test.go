package sessions

import "testing"

// docs/adr/0086 §2's tier table; ADR-0091 §4: an untrusted wake is always AB.
func TestTrustSetFor(t *testing.T) {
	for tier, want := range map[Tier]string{TierOwner: "BC", TierFleet: "BC", TierUntrusted: "AB"} {
		if got := TrustSetFor(tier); got != want {
			t.Errorf("TrustSetFor(%d) = %q, want %q", tier, got, want)
		}
	}
}

// docs/adr/0091 §4: a wake lower than the thread's set is refused; one that lowers nothing is allowed.
func TestLower(t *testing.T) {
	for _, tc := range []struct {
		wake, stored string
		want         bool
	}{
		{"AB", "BC", true},  // an untrusted wake on a write thread
		{"BC", "AB", false}, // lowers nothing
		{"BC", "BC", false},
		{"AB", "AB", false},
		{"B", "BC", true}, // lacks C
		{"BC", "ABC", false},
		{"ABC", "BC", true}, // carries A the thread lacks
	} {
		if got := Lower(tc.wake, tc.stored); got != tc.want {
			t.Errorf("Lower(%q, %q) = %v, want %v", tc.wake, tc.stored, got, tc.want)
		}
	}
}
