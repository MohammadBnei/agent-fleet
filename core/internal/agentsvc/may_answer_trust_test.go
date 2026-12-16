package agentsvc

import (
	"testing"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/auth"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
)

// ADR-0091 §4: a non-owner, non-admin answer into a thread above AB is refused, as PostMessage refuses it.
func TestMayAnswer_RefusesAboveAB(t *testing.T) {
	s := &Server{}
	owner, shared := "alice", "shared"
	thread := func(set string) *sessions.Session {
		return &sessions.Session{Owner: &owner, Visibility: &shared, TrustSet: set}
	}
	alice := Principal{Member: &auth.Identity{Sub: "alice"}}
	bob := Principal{Member: &auth.Identity{Sub: "bob"}}
	admin := Principal{Member: &auth.Identity{Sub: "root", Groups: []string{auth.RequiredGroup}}}
	for _, c := range []struct {
		name string
		p    Principal
		set  string
		ok   bool
	}{
		{"member on a BC thread", bob, "BC", false},
		{"member on an ABC thread", bob, "ABC", false},
		{"member on an AB thread", bob, "AB", true},
		{"owner on a BC thread", alice, "BC", true},
		{"admin on a BC thread", admin, "BC", true},
		{"owner from an island on a BC thread", Principal{Member: alice.Member, Origin: "https://x.example"}, "BC", false},
		{"owner from an island on an AB thread", Principal{Member: alice.Member, Origin: "https://x.example"}, "AB", true},
		{"admin from an island on a BC thread", Principal{Member: admin.Member, Origin: "https://x.example"}, "BC", false},
	} {
		err := s.mayAnswer(c.p, thread(c.set))
		if got := c.p.mayWake(thread(c.set)); got != c.ok { // PostMessage's gate is the same helper
			t.Errorf("%s: mayWake %v, want %v", c.name, got, c.ok)
		}
		if c.ok != (err == nil) {
			t.Errorf("%s: err %v, want ok=%v", c.name, err, c.ok)
		} else if err != nil && connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("%s: code %v", c.name, connect.CodeOf(err))
		}
	}
}

// A role thread has no definition, and its client owns it (docs/adr/0091 step 12): the owning client answers, another
// registered client is refused (canAnswer: not the owner, not a member).
func TestMayAnswer_RoleThreadIsTheOwningClients(t *testing.T) {
	s := &Server{}
	owner := "client:bot"
	thread := &sessions.Session{Owner: &owner, TrustSet: "AB"}
	if err := s.mayAnswer(Principal{Client: "bot"}, thread); err != nil {
		t.Errorf("the owning client: %v", err)
	}
	if err := s.mayAnswer(Principal{Client: "other"}, thread); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("another client: %v, want permission denied", err)
	}
}
