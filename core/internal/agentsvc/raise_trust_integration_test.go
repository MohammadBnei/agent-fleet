//go:build integration

package agentsvc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/auth"
	"github.com/MohammadBnei/agent-fleet/core/internal/dashboard"
	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
	"github.com/MohammadBnei/agent-fleet/core/internal/decisions"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
	"github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1/agentfleetv1connect"
)

// docs/adr/0091 §4: the raise_trust card is the one way an AB session becomes AC. Only the owner (an admin) answers
// it; a member, a guest or an agent is refused and the set stays AB; a payload for another repo or a session that is
// not AB refuses; direct SQL cannot widen.
func TestAnswerDecision_RaiseTrustIsTheOnlyWidening(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := sessions.NewStore(pool)
	transcr := transcript.NewPostgresStore(pool, decisions.OnAppend)
	if _, err := pool.Exec(ctx, `INSERT INTO repos (name, url) VALUES ('notes', 'https://github.com/o/r.git')`); err != nil {
		t.Fatal(err)
	}
	dash := &noWarm{store: store, Server: dashboard.NewServer(store, nil, transcr, nil, nil, nil, nil, nil, sessions.Caps{MaxLive: 5}, nil, nil, nil, "test", "")}
	decs := decisions.NewStore(pool)
	s := &Server{definitions: fakeHeads{{Name: "d", SHA: "sha1"}}, dash: dash, sessions: store, transcr: transcr,
		hub: dashboard.NewHub(), decisions: decs, opener: &fakeOpener{pool: pool}}
	path, h := agentfleetv1connect.NewAgentServiceHandler(s, connect.WithInterceptors(asSub{}))
	mux := http.NewServeMux()
	mux.Handle(path, h)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	c := agentfleetv1connect.NewAgentServiceClient(hs.Client(), hs.URL)

	card := func(set, repo string) (string, string) {
		id, err := store.Create(ctx, sessions.CreateParams{Repo: "notes", TrustSet: set})
		if err != nil {
			t.Fatal(err)
		}
		r, err := decs.Draft(ctx, transcr, decisions.Draft{SessionID: id, From: "system", Ask: "Grant write on " + repo + "?",
			Subject: &agentfleetv1.CardSubject{Kind: "session", Name: id},
			Options: []*agentfleetv1.CardOption{
				{Label: "Approve", Reversible: "partial", Effect: &agentfleetv1.CardEffect{Verb: decisions.VerbRaiseTrust, Payload: `{"repo":"` + repo + `"}`}},
				{Label: "No", Reversible: "yes", Effect: &agentfleetv1.CardEffect{Verb: "handoff"}},
			}})
		if err != nil {
			t.Fatal(err)
		}
		return id, r.ID
	}
	set := func(id string) string { g, _ := store.Get(ctx, id); return g.TrustSet }
	req := func(dec string) *agentfleetv1.AnswerDecisionRequest {
		return &agentfleetv1.AnswerDecisionRequest{DecisionId: dec, OptionId: "1"}
	}

	sid, dec := card("AB", "o/r")
	for _, who := range []string{"bob", "carol"} { // a member, a guest
		// Refused, as permission_denied or, for a console session a member cannot see, not_found.
		if _, err := c.AnswerDecision(ctx, as(who, req(dec))); err == nil {
			t.Errorf("%s answering the raise card: %v", who, err)
		}
	}
	if _, err := s.AnswerDecision(withPrincipal(ctx, Principal{Client: "bot"}), connect.NewRequest(req(dec))); connect.CodeOf(err) == 0 {
		t.Error("a client answered the raise card")
	}
	if got := set(sid); got != "AB" {
		t.Fatalf("a refused answer moved the set to %q", got)
	}
	// An agent's own reply entry to the card does not answer it either.
	if _, err := transcr.Append(ctx, sid, "agent", `{"card":"`+dec+`","optionId":"1"}`, "answer", ""); err == nil {
		if r, _ := decs.Get(ctx, dec); r.State == decisions.Answered {
			t.Error("an agent answered the raise card")
		}
	}
	if got := set(sid); got != "AB" {
		t.Fatalf("an agent reply moved the set to %q", got)
	}

	// The owner's answer raises it, and records who answered.
	if _, err := c.AnswerDecision(ctx, as("root", req(dec))); err != nil {
		t.Fatalf("owner answer: %v", err)
	}
	if got := set(sid); got != "AC" {
		t.Fatalf("after the owner's approval: %q, want AC", got)
	}
	if r, _ := decs.Get(ctx, dec); r.State != decisions.Answered || r.AnsweredBy == "" || r.AnsweredAt == nil {
		t.Errorf("who and when are not recorded: %+v", r)
	}

	// A card for another repo than the session's, and one for a session that is not AB, refuse; the set holds.
	sid2, dec2 := card("AB", "o/other")
	if _, err := c.AnswerDecision(ctx, as("root", req(dec2))); connect.CodeOf(err) != connect.CodeFailedPrecondition || set(sid2) != "AB" {
		t.Errorf("a card for another repo: %v, set %q", err, set(sid2))
	}
	sid3, dec3 := card("BC", "o/r")
	if _, err := c.AnswerDecision(ctx, as("root", req(dec3))); connect.CodeOf(err) != connect.CodeFailedPrecondition || set(sid3) != "BC" {
		t.Errorf("a BC session: %v, set %q", err, set(sid3))
	}

	// The raise is the only widening: a plain UPDATE of an AB session still fails.
	sid4, dec4 := card("AB", "o/r")
	for _, to := range []string{"BC", "AC", "ABC"} {
		if _, err := pool.Exec(ctx, `UPDATE sessions SET trust_set = $2 WHERE id = $1`, sid4, to); err == nil || !strings.Contains(err.Error(), "only narrows") {
			t.Errorf("direct widening AB to %s: %v", to, err)
		}
	}

	// Another card on the same repo (another alert session's, or this session's own plan card) does not stale it.
	other, err := store.Create(ctx, sessions.CreateParams{Repo: "notes", TrustSet: "AB"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decs.Draft(ctx, transcr, decisions.Draft{SessionID: other, From: "system", Ask: "Anything on o/r?",
		Subject: &agentfleetv1.CardSubject{Kind: "repo", Repo: "o/r"},
		Options: []*agentfleetv1.CardOption{
			{Label: "Yes", Reversible: "yes", Effect: &agentfleetv1.CardEffect{Verb: "handoff"}},
			{Label: "No", Reversible: "yes", Effect: &agentfleetv1.CardEffect{Verb: "handoff"}},
		}}); err != nil {
		t.Fatal(err)
	}
	if r, _ := decs.Get(ctx, dec4); r.State != decisions.Open {
		t.Errorf("a card on the same repo made the raise card %q", r.State)
	}
}

// A raise whose effect fails after the owner's answer stands (the pod would not warm) is retryable: core files a
// fresh card under a key of its own, says so in the failure note, and answering that card raises the session.
func TestAnswerDecision_FailedRaiseFilesAFreshCard(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := sessions.NewStore(pool)
	transcr := transcript.NewPostgresStore(pool, decisions.OnAppend)
	if _, err := pool.Exec(ctx, `INSERT INTO repos (name, url) VALUES ('notes', 'https://github.com/o/r.git')`); err != nil {
		t.Fatal(err)
	}
	dash := &noWarm{store: store, Server: dashboard.NewServer(store, nil, transcr, nil, nil, nil, nil, nil, sessions.Caps{MaxLive: 5}, nil, nil, nil, "test", "")}
	decs := decisions.NewStore(pool)
	op := &fakeOpener{pool: pool, failRaise: errors.New("no pod")}
	s := &Server{definitions: fakeHeads{{Name: "d", SHA: "sha1"}}, dash: dash, sessions: store, transcr: transcr,
		hub: dashboard.NewHub(), decisions: decs, opener: op}
	id, err := store.Create(ctx, sessions.CreateParams{Repo: "notes", TrustSet: "AB"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := decs.Draft(ctx, transcr, decisions.Draft{SessionID: id, From: "system", IdempotencyKey: decisions.RaiseKey(id, ""),
		Ask: "Grant write?", Subject: &agentfleetv1.CardSubject{Kind: "session", Name: id},
		Options: []*agentfleetv1.CardOption{
			{Label: "Approve", Reversible: "partial", Effect: &agentfleetv1.CardEffect{Verb: decisions.VerbRaiseTrust, Payload: `{"repo":"o/r"}`}},
			{Label: "No", Reversible: "yes", Effect: &agentfleetv1.CardEffect{Verb: "handoff"}},
		}})
	if err != nil {
		t.Fatal(err)
	}
	owner := withPrincipal(ctx, Principal{Member: &auth.Identity{Sub: "root", Groups: []string{auth.RequiredGroup}}})
	answer := func(dec string) error {
		_, err := s.AnswerDecision(owner, connect.NewRequest(&agentfleetv1.AnswerDecisionRequest{DecisionId: dec, OptionId: "1"}))
		return err
	}
	if err := answer(r.ID); err == nil {
		t.Fatal("the failing raise answered without an error")
	}
	if got, _ := store.Get(ctx, id); got.TrustSet != "AB" {
		t.Fatalf("a failed raise moved the set to %q", got.TrustSet)
	}
	var fresh string
	if err := pool.QueryRow(ctx, `SELECT id FROM decisions WHERE session_id = $1 AND kind = 'card' AND state = 'open'`, id).Scan(&fresh); err != nil || fresh == r.ID {
		t.Fatalf("no fresh open card: %q, %v", fresh, err)
	}
	var note string
	if err := pool.QueryRow(ctx, `SELECT text FROM transcript WHERE session_id = $1 AND "from" = 'system' AND type = 'discussion' AND text LIKE 'The owner answered card %'`, id).Scan(&note); err != nil || !strings.Contains(note, fresh) {
		t.Fatalf("the failure note does not name the new card %s: %q, %v", fresh, note, err)
	}
	// The retry: the same failure again files another fresh card (a different key), and once it works the raise lands.
	op.failRaise = nil
	if err := answer(fresh); err != nil {
		t.Fatalf("answering the fresh card: %v", err)
	}
	if got, _ := store.Get(ctx, id); got.TrustSet != "AC" {
		t.Fatalf("after the retry: %q, want AC", got.TrustSet)
	}
}
