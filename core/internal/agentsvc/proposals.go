package agentsvc

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/errkeys"
	"github.com/MohammadBnei/agent-fleet/core/internal/roles"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// The game's yes (ADR-0091, amendment 2026-12-25): the game server reads a proposal from the voice's thread, never from
// the browser. That is the one thing a client may read of a character, and only this far: the client ukubi-game (game on
// kind), a character whose row has the role voice, and of its thread the propose_work calls, the arrange calls with verb try, and their own results.
// What the owner and the voice say to each other never leaves. Not Watch, not List, not Post.

// proposeTool is the tool's name as the worker writes it into a call row.
const proposeTool = "mcp__agent-fleet-sidecar__propose_work"

// arrangeTool is arrange's: of its calls the game reads the ones whose verb is "try" and no other (a path, and all else, stay unread),
// so that its server reads the number's name from the talk and never from the page (docs/adr/0091 amendment 2026-12-26).
const arrangeTool = "mcp__agent-fleet-sidecar__arrange"

// kept says whether a call row is one the game may read: a propose_work call, or a direct arrange call with verb try.
func kept(tool, via string, input json.RawMessage) bool {
	if tool == proposeTool {
		return true
	}
	if tool != arrangeTool || via != "" {
		return false
	}
	var in struct {
		Verb string `json:"verb"`
	}
	return json.Unmarshal(input, &in) == nil && in.Verb == "try"
}

var errNotProposals = errkeys.Connect(connect.CodePermissionDenied, errkeys.KeyInternal, errors.New("a client reads only the proposals of the voice"))

// proposalsOnly is nil when p may read the proposals of the named character.
func (s *Server) proposalsOnly(ctx context.Context, p Principal, name string) error {
	if p.Client != "ukubi-game" && p.Client != "game" {
		return errNotProposals
	}
	if s.sessions == nil {
		return errNotProposals
	}
	row, err := s.sessions.CharacterRowByName(ctx, name)
	if errors.Is(err, sessions.ErrNotFound) {
		return errkeys.Connect(connect.CodeNotFound, errkeys.KeyCharacterNotFound, errors.New("no such character"))
	}
	if err != nil {
		return errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}
	if row.Role != roles.Voice {
		return errNotProposals
	}
	return nil
}

// proposalPick collects the propose_work calls from since, at most limit, and the result of each call it keeps, wherever
// that result stands after it: a call is never returned without its result when the result exists, whatever the page's
// size. A call with no result row is not known yet, and a reader counts it as not passed (isError false is the only
// pass). A result whose call is not kept is dropped.
type proposalPick struct {
	limit int
	ids   map[string]bool // a kept call's id: true while its result is awaited
	open  int
	calls int
	out   []transcript.Entry
	next  int64 // the first call left out, once the limit is met
	full  bool
}

// add takes the next entry of the thread, in order, and says whether the scan can stop.
func (p *proposalPick) add(e transcript.Entry) bool {
	if p.ids == nil {
		p.ids = map[string]bool{}
	}
	switch e.Type {
	case "assistant":
		var c struct {
			ID    string          `json:"id"`
			Tool  string          `json:"tool"`
			Via   string          `json:"via"`
			Input json.RawMessage `json:"input"`
		}
		if json.Unmarshal([]byte(e.Text), &c) != nil || !kept(c.Tool, c.Via, c.Input) || c.ID == "" {
			break
		}
		if p.calls >= p.limit {
			if !p.full {
				p.full, p.next = true, e.Seq
			}
			break
		}
		p.ids[c.ID] = true
		p.open++
		p.calls++
		p.out = append(p.out, e)
	case "user":
		var r struct {
			ID string `json:"toolUseId"`
		}
		if strings.Contains(e.Text, "toolUseId") && json.Unmarshal([]byte(e.Text), &r) == nil && p.ids[r.ID] {
			p.ids[r.ID] = false
			p.open--
			p.out = append(p.out, e)
		}
	}
	return p.full && p.open == 0
}

// readProposals is ReadCharacterThread for the game: the proposals and their results, nothing else.
func (s *Server) readProposals(ctx context.Context, p Principal, req *agentfleetv1.ReadCharacterThreadRequest) (*connect.Response[agentfleetv1.ReadCharacterThreadResponse], error) {
	if err := s.proposalsOnly(ctx, p, req.GetName()); err != nil {
		return nil, err
	}
	id, err := s.threadSession(ctx, req.GetName(), req.GetThread())
	if err != nil {
		return nil, err
	}
	limit := int(req.GetLimit())
	if limit <= 0 || limit > threadPage {
		limit = threadPage
	}
	pick := proposalPick{limit: limit}
	cur := req.GetSince()
	for {
		entries, next, err := s.transcr.ReadSince(ctx, id, cur, threadPage)
		if err != nil {
			return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
		}
		for _, e := range entries {
			if e.ThreadKey == req.GetThread() && pick.add(e) {
				return s.proposalResponse(p, pick, pick.next), nil
			}
		}
		cur = next
		if len(entries) < threadPage {
			end := cur
			if pick.full {
				end = pick.next
			}
			return s.proposalResponse(p, pick, end), nil
		}
	}
}

func (s *Server) proposalResponse(p Principal, pick proposalPick, next int64) *connect.Response[agentfleetv1.ReadCharacterThreadResponse] {
	out := make([]*agentfleetv1.Entry, 0, len(pick.out))
	for _, e := range pick.out {
		out = append(out, entryToProto(p, e))
	}
	return connect.NewResponse(&agentfleetv1.ReadCharacterThreadResponse{Entries: out, NextSeq: next})
}
