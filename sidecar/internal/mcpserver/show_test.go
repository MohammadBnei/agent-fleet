package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

// blinker is Tinker's own smallest preset, the world the voice's prompt shows.
const blinker = `{"claims":[{"key":"","node":"r","since":0}],"fell":[],"items":[],"links":[{"a":"n","b":"r","id":"n~r","kind":"cause"},{"a":"r","b":"n","id":"r~n","kind":"cause","not":true}],"mem":{},"nodes":[{"behaviour":"any","form":"When","id":"n","label":"NOT","x":-3,"z":0},{"behaviour":"wait","form":"When","id":"r","label":"wait","params":{"delay":1},"x":3,"z":0}],"seq":0,"tick":0,"tickSeconds":1,"v":5}`

func TestShow(t *testing.T) {
	call := func(h func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error), args map[string]any) (string, bool) {
		var r mcp.CallToolRequest
		r.Params.Arguments = args
		res, _ := h(context.Background(), r)
		return res.Content[0].(mcp.TextContent).Text, res.IsError
	}
	h := showHandler(nil)
	var world map[string]any
	if err := json.Unmarshal([]byte(blinker), &world); err != nil {
		t.Fatal(err)
	}
	// as an object and as its text
	for _, w := range []any{world, blinker} {
		out, bad := call(h, map[string]any{"name": "the blinker", "world": w})
		if bad || !strings.Contains(out, `"name":"the blinker"`) || !strings.Contains(out, `"nodes":[`) {
			t.Errorf("a valid world: %q %v", out, bad)
		}
	}
	// the loader's own words come back
	bad := strings.Replace(blinker, `"b":"r"`, `"b":"nowhere"`, 1)
	out, isErr := call(h, map[string]any{"name": "x", "world": bad})
	t.Logf("loader says: %s", out)
	if !isErr || !strings.HasPrefix(out, "the world does not load: ") || len(out) < 40 {
		t.Errorf("a broken world passed or lost the loader's words: %q", out)
	}
	// the loader's words are cut: nested nulls make them megabytes
	deep := strings.Repeat("[", 900) + "null" + strings.Repeat("]", 900)
	deepWorld := `{"claims":` + deep + `,"fell":[],"items":[],"links":[],"mem":{},"nodes":[],"seq":0,"tick":0,"tickSeconds":1,"v":5}`
	if out, isErr := call(h, map[string]any{"name": "x", "world": deepWorld}); !isErr || len(out) > maxLoaderSay+100 {
		t.Errorf("the loader's words are %d bytes", len(out))
	}
	// what comes back is what was checked: an unknown field is gone, a long label and a hidden character are refused
	withExtra := strings.Replace(blinker, `"seq":0`, `"seq":0,"zzz":"unknown"`, 1)
	if out, isErr := call(h, map[string]any{"name": "x", "world": withExtra}); isErr || strings.Contains(out, "zzz") {
		t.Errorf("an unknown field came back: %q", out)
	}
	if _, isErr := call(h, map[string]any{"name": "x", "world": strings.Replace(blinker, `"label":"wait"`, `"label":"`+strings.Repeat("w", 5000)+`"`, 1)}); !isErr {
		t.Error("a 5000 character label passed")
	}
	// an escaped control character (the JSON text holds \u0007, not the character) is refused too
	if _, isErr := call(h, map[string]any{"name": "x", "world": strings.Replace(blinker, `"label":"wait"`, `"label":"a\u0007b"`, 1)}); !isErr {
		t.Error("an escaped control character passed")
	}
	if _, isErr := call(h, map[string]any{"name": "x", "world": strings.Replace(blinker, `"label":"wait"`, `"label":"a`+string(rune(0x202E))+`b"`, 1)}); !isErr {
		t.Error("a bidirectional label passed")
	}
	if _, isErr := call(h, map[string]any{"name": "x", "world": "not json"}); !isErr {
		t.Error("text that is not JSON passed")
	}
	// the cap: about five things
	nodes := []string{}
	for i := 0; i < 8; i++ {
		nodes = append(nodes, fmt.Sprintf(`{"behaviour":"any","form":"When","id":"n%d","label":"x","x":%d,"z":0}`, i, i))
	}
	many := `{"claims":[],"fell":[],"items":[],"links":[],"mem":{},"nodes":[` + strings.Join(nodes, ",") + `],"seq":0,"tick":0,"tickSeconds":1,"v":5}`
	if out, isErr := call(h, map[string]any{"name": "x", "world": many}); !isErr || !strings.Contains(out, "about five things") {
		t.Errorf("eight nodes passed: %q", out)
	}
	if _, isErr := call(h, map[string]any{"name": "x", "world": strings.Repeat(" ", maxWorldBytes+1) + blinker}); !isErr {
		t.Error("an oversize world passed")
	}
	for _, n := range []string{"", strings.Repeat("a", maxShowName+1), "a" + string(rune(0x202E)) + "b"} {
		if _, isErr := call(h, map[string]any{"name": n, "world": blinker}); !isErr {
			t.Errorf("name %q passed", n)
		}
	}
	if _, isErr := call(showHandler(func(context.Context) bool { return false }), map[string]any{"name": "x", "world": blinker}); !isErr {
		t.Error("an ungranted session ran show")
	}
	if !notInScript["show"] {
		t.Error("show is a direct call")
	}
}
