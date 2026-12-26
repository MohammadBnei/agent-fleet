package agentsvc

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
)

func entry(typ, text string) transcript.Entry { return transcript.Entry{Type: typ, Text: text} }

func (p *proposalPick) all(es ...transcript.Entry) {
	for _, e := range es {
		if p.add(e) {
			return
		}
	}
}

func seqd(seq int64, typ, text string) transcript.Entry {
	e := entry(typ, text)
	e.Seq = seq
	return e
}

// ADR-0091 amendment 2026-12-25: of the voice's thread the game reads the propose_work calls and their own results, and
// nothing the owner and the voice say, no other tool, no result of another call.
func TestProposalPickKeepsOnlyProposeWork(t *testing.T) {
	const call = `{"id":"%s","tool":"mcp__agent-fleet-sidecar__propose_work","input":{}}`
	p := proposalPick{limit: 10}
	p.all(
		seqd(1, "discussion", "what is red in the cluster?"),
		seqd(2, "assistant", "Two PRs wait for a review."),
		seqd(3, "assistant", `{"id":"t1","tool":"mcp__agent-fleet-sidecar__forge_read","input":{},"via":""}`),
		seqd(4, "user", `{"toolUseId":"t1","isError":false,"content":"secret page"}`),
		seqd(5, "assistant", strings.Replace(call, "%s", "p1", 1)),
		seqd(6, "assistant", strings.Replace(call, "%s", "p2", 1)),
		seqd(7, "user", `{"toolUseId":"p1","isError":false,"content":"ok"}`),
		seqd(8, "user", `{"toolUseId":"p2","isError":true,"content":"refused"}`),
		seqd(9, "user", `{"toolUseId":"zz","isError":false,"content":"x"}`),
		seqd(10, "user", "toolUseId p1 in the owner's own words"),
		seqd(11, "assistant", "not json mcp__agent-fleet-sidecar__propose_work"),
		seqd(12, "system", strings.Replace(call, "%s", "p3", 1)),
	)
	var got []int64
	for _, e := range p.out {
		got = append(got, e.Seq)
	}
	if !slices.Equal(got, []int64{5, 6, 7, 8}) {
		t.Errorf("kept seqs %v, want [5 6 7 8]", got)
	}
}

// Try it on: of arrange the game reads the calls with verb try, with their results, and no other.
func TestProposalPickKeepsArrangeTryAndNoOtherArrange(t *testing.T) {
	arr := func(id, verb, via string) string {
		return `{"id":"` + id + `","tool":"mcp__agent-fleet-sidecar__arrange","input":{"verb":"` + verb + `","target":"mushrooms","value":0.25},"via":"` + via + `"}`
	}
	res := func(id string, bad bool) string {
		return fmt.Sprintf(`{"toolUseId":"%s","isError":%v,"content":"x"}`, id, bad)
	}
	p := proposalPick{limit: 10}
	p.all(
		seqd(1, "assistant", arr("a1", "try", "")),
		seqd(2, "user", res("a1", false)),
		seqd(3, "assistant", arr("a2", "path", "")),
		seqd(4, "user", res("a2", false)),
		seqd(5, "assistant", arr("a3", "try", "run_code")),
		seqd(6, "user", res("a3", false)),
		seqd(7, "assistant", `{"id":"a4","tool":"mcp__agent-fleet-sidecar__arrange","input":"not an object"}`),
		seqd(8, "user", res("a4", false)),
		seqd(9, "assistant", `{"id":"a5","tool":"mcp__agent-fleet-sidecar__arrange"}`),
		seqd(10, "assistant", arr("a6", "try", "")),
		seqd(11, "user", res("a6", true)),
	)
	var got []int64
	for _, e := range p.out {
		got = append(got, e.Seq)
	}
	// the call and its result, errors included (the reader counts only isError false as a pass)
	if !slices.Equal(got, []int64{1, 2, 10, 11}) {
		t.Errorf("kept seqs %v, want [1 2 10 11]", got)
	}
}

// A call comes back with its result whatever the page's size, and a call whose result is not there yet comes back alone.
func TestProposalPickNeverSplitsACallFromItsResult(t *testing.T) {
	const call = `{"id":"%s","tool":"mcp__agent-fleet-sidecar__propose_work","input":{}}`
	c := func(id string) string { return strings.Replace(call, "%s", id, 1) }
	r := func(id string) string { return `{"toolUseId":"` + id + `","isError":true}` }
	p := proposalPick{limit: 1}
	done := false
	for _, e := range []transcript.Entry{seqd(1, "assistant", c("a")), seqd(2, "assistant", c("b")), seqd(3, "discussion", "x"), seqd(4, "user", r("b")), seqd(5, "user", r("a"))} {
		if p.add(e) {
			done = true
			break
		}
	}
	var got []int64
	for _, e := range p.out {
		got = append(got, e.Seq)
	}
	if !done || !slices.Equal(got, []int64{1, 5}) || p.next != 2 {
		t.Errorf("limit 1: done %v, kept %v, next %d; want the call 1 with its result 5 and next 2", done, got, p.next)
	}
	q := proposalPick{limit: 5}
	q.all(seqd(1, "assistant", c("a")))
	if len(q.out) != 1 || q.open != 1 {
		t.Errorf("a call with no result yet: kept %d, open %d", len(q.out), q.open)
	}
}

// Every client but ukubi-game (and game on kind) is refused before any row is read, and so is a player's browser path.
func TestProposalsOnlyIsTheGamesAlone(t *testing.T) {
	s := &Server{}
	for _, c := range []string{"bridge", "foreman", "mac", "other", ""} {
		if err := s.proposalsOnly(context.Background(), Principal{Client: c}, "land-voice"); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("client %q: %v", c, err)
		}
	}
	// the game's two names pass the name check and stop at the row (no store here), never open
	for _, c := range []string{"ukubi-game", "game"} {
		if err := s.proposalsOnly(context.Background(), Principal{Client: c}, "land-voice"); err == nil {
			t.Errorf("client %q read with no row", c)
		}
	}
}

// Only the one method is the game's: the same principal may not watch, list, post or read a run.
func TestOnlyReadCharacterThreadIsTheGames(t *testing.T) {
	for _, proc := range characterCalls {
		want := proc == "/agentfleet.v1.AgentService/ReadCharacterThread"
		if got := allowed(proc, Principal{Client: "ukubi-game"}); got != want {
			t.Errorf("%s: ukubi-game allowed %v, want %v", proc, got, want)
		}
	}
	if allowed("/agentfleet.v1.AgentService/PostToCharacter", Principal{Client: "ukubi-game"}) {
		t.Error("a client posts to a character")
	}
}
