package sessions

import "strings"

// Tier is the trust of what triggered a session (docs/adr/0086 §2, matching docs/adr/0082 §2).
type Tier int

const (
	TierOwner     Tier = iota // T0: the owner, an owner surface, an owner-created schedule
	TierFleet                 // T1: a fleet event or Invoke whose cause and publisher lack A
	TierUntrusted             // an alert, a T2/T3 subject, or an event/Invoke from a session holding A
)

// TrustSetFor is the set a session gets at create (docs/adr/0086 §2, 0091 §4): an untrusted trigger is always AB,
// every other tier BC.
func TrustSetFor(t Tier) string {
	if t == TierUntrusted {
		return "AB"
	}
	return "BC"
}

// TrustFor is TrustSetFor under the name every create path uses.
func TrustFor(t Tier) string { return TrustSetFor(t) }

// Lower reports whether a wake with set wake is less trusted than a thread stored with stored (ADR-0091 §4): it
// carries A where the thread does not, or it lacks a B or C the thread holds. Lacking A is never lower.
func Lower(wake, stored string) bool {
	if HoldsTrust(wake, "A") && !HoldsTrust(stored, "A") {
		return true
	}
	for _, l := range []string{"B", "C"} {
		if HoldsTrust(stored, l) && !HoldsTrust(wake, l) {
			return true
		}
	}
	return false
}

// HoldsTrust reports whether set holds letter.
func HoldsTrust(set, letter string) bool { return strings.Contains(set, letter) }
