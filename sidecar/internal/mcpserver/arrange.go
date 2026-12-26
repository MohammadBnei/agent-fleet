package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/MohammadBnei/agent-fleet/sidecar/internal/coreclient"
)

// The voice's two tools have no effect of their own: each validates and returns, and the page reads the call from the
// character's thread (docs/adr/0091 amendment 2026-12-25). They are two tools because their shapes differ.

// arrangeVerbs are the verbs arrange knows. Add one here and the page learns it.
var arrangeVerbs = map[string]bool{"path": true, "try": true}

// tryName is a number of the land's table by name (cmd/game/websrc/land-knobs.ts); the sidecar knows no table, the page keeps the value in its range.
var tryName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// tryMost bounds what a try may carry: a finite number, never a size that is meant to break a page.
const tryMost = 1e9

// arrangeTarget is a place by name: owner/repo, owner/repo#12, an app or a namespace. No spaces, no markup.
var arrangeTarget = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/#:-]{0,127}$`)

// proposeRoles are the roles the voice may ask for; the owner's yes opens the run with the Invoke the game already uses.
var proposeRoles = []string{"dev", "reviewer", "ops"}

var proposeRepo = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}(/[A-Za-z0-9][A-Za-z0-9._-]{0,99})?$`)

const maxBrief = 4000

// What each role really can do, said the same way wherever the voice or the owner reads it (the tool's description, the
// voice's prompt, the tile): ops is not read-only.
const proposeRolesTrue = "dev builds on a branch and opens a pull request; reviewer reads one pull request and posts a verdict; ops watches the cluster and can open issues and pull requests and change the forge and fleet-sandbox"

var (
	// takeForm is the dev preset's own trigger: "Take <owner>/<repo> #<n>" makes the worker fetch an issue the owner has not
	// seen. A brief must hold the whole order, so the form is refused. So is an ORDER header, which that preset obeys.
	takeForm  = regexp.MustCompile(`(?i)\btake\s+[A-Za-z0-9._/-]+\s*#\d+`)
	orderLine = regexp.MustCompile(`(?im)^\s*ORDER\s`)
	blankRun  = regexp.MustCompile(`\n([ \t]*\n){3,}`)
	issueRef  = regexp.MustCompile(`[A-Za-z0-9._/-]*#\d+|https?://\S+`)
)

// hiddenChar finds a character that hides or reorders text: control, bidirectional, zero-width, tag characters (Unicode
// categories Cc and Cf) and the line and paragraph separators, except newline and tab.
func hiddenChar(s string) (rune, bool) {
	for _, r := range s {
		if r != '\n' && r != '\t' && (unicode.In(r, unicode.Cc, unicode.Cf) || r == 0x2028 || r == 0x2029) {
			return r, true
		}
	}
	return 0, false
}

// briefProblem is why a brief is refused, or "": a character that hides or reorders text (control, bidirectional,
// zero-width, tag characters: Unicode categories Cc and Cf, and the line and paragraph separators, except newline and
// tab), a long run of blank lines, a form that sends the worker elsewhere for the order, or a bare reference.
func briefProblem(brief string) string {
	if r, bad := hiddenChar(brief); bad {
		return fmt.Sprintf("the brief holds the character U+%04X, which hides or moves text", r)
	}
	// Go's \s knows ASCII blanks only: a no-break or ideographic space would hide "Take" or "ORDER" from the forms below
	// while the worker reads it as a space. Every separator (Unicode Z) becomes a plain space before matching.
	brief = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Z, r) {
			return ' '
		}
		return r
	}, brief)
	switch {
	case blankRun.MatchString(brief):
		return "the brief has a long run of blank lines"
	case takeForm.MatchString(brief), orderLine.MatchString(brief):
		return "the brief must hold the whole order: do not write a Take <repo> #<n> form or an ORDER line"
	case len(strings.Fields(issueRef.ReplaceAllString(brief, ""))) < 4:
		return "the brief must hold the whole order, not a reference to one"
	}
	return ""
}

// granted answers whether this session's spec grants the tool. It fails closed: a spec that cannot be read grants
// nothing (the tools/list filter opens in that case, so it is not the wall). nil means no spec to ask, as in a test.
type granted func(ctx context.Context) bool

func (g granted) refuses(ctx context.Context) bool { return g != nil && !g(ctx) }

// grantedBy reads the session's pinned spec through core and refuses on any error. The read is bounded by
// specFetchTimeout, and the answer is kept once read: the spec is pinned for the session, so only a failed read is
// tried again on the next call.
func grantedBy(core *coreclient.Client, tool string) granted {
	if core == nil {
		return nil
	}
	var mu sync.Mutex
	var known, ok bool
	return func(ctx context.Context) bool {
		mu.Lock()
		defer mu.Unlock()
		if known {
			return ok
		}
		fctx, cancel := context.WithTimeout(ctx, specFetchTimeout)
		defer cancel()
		resp, err := core.GetTask(fctx)
		if err != nil {
			return false
		}
		known, ok = true, slices.Contains(resp.GetAgentSpec().GetSidecarTools(), tool)
		return ok
	}
}

func arrangeHandler(g granted) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if g.refuses(ctx) {
			return mcp.NewToolResultError("this session does not grant arrange"), nil
		}
		verb, target := req.GetString("verb", ""), req.GetString("target", "")
		if !arrangeVerbs[verb] {
			return mcp.NewToolResultError(fmt.Sprintf("unknown verb %q: the verbs are path and try", verb)), nil
		}
		if verb == "try" {
			v, ok := req.GetArguments()["value"].(float64)
			switch {
			case !tryName.MatchString(target):
				return mcp.NewToolResultError("target must be the name of a number of the land: a-z, 0-9 and -, from the table in land-knobs.ts"), nil
			case !ok || math.IsNaN(v) || math.Abs(v) > tryMost:
				return mcp.NewToolResultError("value must be a finite number"), nil
			}
			b, _ := json.Marshal(map[string]any{"verb": verb, "target": target, "value": v})
			return mcp.NewToolResultText(string(b) + "\nOnly tried on the owner's screen: the page keeps the value inside that number's range and ignores a name it does not know, so say only what you asked for."), nil
		}
		if _, has := req.GetArguments()["value"]; has {
			return mcp.NewToolResultError("verb path takes no value"), nil
		}
		if !arrangeTarget.MatchString(target) {
			return mcp.NewToolResultError("target must be a place: owner/repo, owner/repo#12, an app or a namespace"), nil
		}
		b, _ := json.Marshal(map[string]string{"verb": verb, "target": target})
		return mcp.NewToolResultText(string(b)), nil
	}
}

func proposeWorkHandler(g granted) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if g.refuses(ctx) {
			return mcp.NewToolResultError("this session does not grant propose_work"), nil
		}
		role, repo, brief := req.GetString("role", ""), req.GetString("repo", ""), req.GetString("brief", "")
		switch {
		case !slices.Contains(proposeRoles, role):
			return mcp.NewToolResultError(fmt.Sprintf("role must be one of %s", strings.Join(proposeRoles, ", "))), nil
		case !proposeRepo.MatchString(repo):
			return mcp.NewToolResultError("repo must be a fleet repo name, or owner/name"), nil
		case strings.TrimSpace(brief) == "" || utf8.RuneCountInString(brief) > maxBrief || !utf8.ValidString(brief):
			return mcp.NewToolResultError(fmt.Sprintf("brief must be the exact order, 1 to %d characters", maxBrief)), nil
		}
		// ponytail: the sidecar knows no list of the fleet's repos, so a lookalike owner/name passes here. The game server
		// resolves it against the fleet's repos before it shows the tile (docs/adr/0091 amendment 2026-12-25).
		if p := briefProblem(brief); p != "" {
			return mcp.NewToolResultError(p), nil
		}
		b, _ := json.Marshal(map[string]string{"role": role, "repo": repo, "brief": brief})
		return mcp.NewToolResultText(string(b) + "\nNothing has started: the owner sees this on a tile and must say yes first."), nil
	}
}
