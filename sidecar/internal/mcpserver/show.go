package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"git.bnei.dev/MohammadBnei/tinker/tick"
	"git.bnei.dev/MohammadBnei/tinker/tick/v5json"
)

// show has no effect of its own, as arrange and propose_work have none: it checks the world with Tinker's own Go loader
// (the package v5json, which pulls in only tinker's graph and tick, and nothing outside the standard library) and
// returns it. The page runs it with Tinker's engine. A world the loader refuses comes back in the loader's own words,
// so the mind can mend it. The version is the one ukubi-game pins.
const (
	maxWorldBytes = 6000 // a drawing of about five things is far smaller
	maxWorldNodes = 7    // about five, with a little room
	maxShowName   = 60
	maxLabel      = 40   // runes of a node's label or any attribute
	maxLoaderSay  = 2000 // bytes of the loader's words; nested nulls make it megabytes
)

// hiddenIn finds a hidden character in any string or key of a decoded JSON value.
func hiddenIn(v any) (rune, bool) {
	switch x := v.(type) {
	case string:
		return hiddenChar(x)
	case []any:
		for _, e := range x {
			if r, bad := hiddenIn(e); bad {
				return r, true
			}
		}
	case map[string]any:
		for k, e := range x {
			if r, bad := hiddenChar(k); bad {
				return r, true
			}
			if r, bad := hiddenIn(e); bad {
				return r, true
			}
		}
	}
	return 0, false
}

// clip keeps the first n bytes of s, on a rune boundary, and says it cut.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + " ... [the loader says more]"
}

func showHandler(g granted) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if g.refuses(ctx) {
			return mcp.NewToolResultError("this session does not grant show"), nil
		}
		name := req.GetString("name", "")
		if name == "" || utf8.RuneCountInString(name) > maxShowName || !utf8.ValidString(name) {
			return mcp.NewToolResultError(fmt.Sprintf("name is a short title of the drawing, 1 to %d characters", maxShowName)), nil
		}
		if r, bad := hiddenChar(name); bad {
			return mcp.NewToolResultError(fmt.Sprintf("the name holds the character U+%04X, which hides or moves text", r)), nil
		}
		// The world is Tinker's JSON, given as an object or as its text.
		var raw []byte
		switch w := req.GetArguments()["world"].(type) {
		case string:
			raw = []byte(w)
		case nil:
			return mcp.NewToolResultError("world is required: a Tinker world as JSON"), nil
		default:
			raw, _ = json.Marshal(w)
		}
		if len(raw) > maxWorldBytes {
			return mcp.NewToolResultError(fmt.Sprintf("the world is %d bytes: one idea in about five things, at most %d bytes", len(raw), maxWorldBytes)), nil
		}
		g2, m, err := v5json.Load(raw)
		if err != nil {
			return mcp.NewToolResultError("the world does not load: " + clip(err.Error(), maxLoaderSay)), nil
		}
		if n := len(g2.Nodes()); n > maxWorldNodes {
			return mcp.NewToolResultError(fmt.Sprintf("the world has %d nodes: one idea in about five things, at most %d", n, maxWorldNodes)), nil
		}
		// What is returned is what was checked: Tinker's own export of the loaded world, so a field the loader does not know
		// is gone, and every string of it is held to the name's rule.
		for _, n := range g2.Nodes() {
			for k, v := range n.Attrs {
				if l := utf8.RuneCountInString(v); l > maxLabel {
					return mcp.NewToolResultError(fmt.Sprintf("node %q: %s is %d characters, at most %d: say it shorter", n.ID, k, l, maxLabel)), nil
				}
			}
		}
		exported := tick.ExportV5(g2, m)
		// the export escapes a control character, so look at every decoded string and key, not at the text
		var decoded any
		_ = json.Unmarshal(exported, &decoded)
		if r, bad := hiddenIn(decoded); bad {
			return mcp.NewToolResultError(fmt.Sprintf("the world holds the character U+%04X, which hides or moves text", r)), nil
		}
		b, _ := json.Marshal(map[string]any{"name": name, "world": json.RawMessage(exported)})
		return mcp.NewToolResultText(string(b)), nil
	}
}
