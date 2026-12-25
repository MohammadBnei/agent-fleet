package mcpserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/MohammadBnei/agent-fleet/sidecar/internal/coderun"
)

// recordDirect makes a read tool the voice calls itself write the same record as one inside run_code, by the same code
// (observer): a begin row and an end row, via "direct", id "direct-<hex>", beside the raw rows the worker writes for the
// same call (via "", tool "mcp__agent-fleet-sidecar__<name>", id "toolu_..."). The page reads the record and never parses
// the raw answer. It records only when the session's spec grants the voice's own tool (g): other roles' calls stay as they
// were. The write is as bounded as run_code's: a record that takes over 3 s is dropped, and the call waits for its rows up
// to 3 s.
func recordDirect(open OpenNote, g granted, name string, h server.ToolHandlerFunc) server.ToolHandlerFunc {
	if open == nil {
		return h
	}
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if _, inScript := ctx.Value(wholeKey{}).(*wholeBox); inScript || g.refuses(ctx) {
			return h(ctx, req) // run_code records the call itself, once, and with the whole lines
		}
		box := &wholeBox{}
		ctx = withWholeBox(ctx, box)
		obs, stop := open(ctx).observer(viaDirect, box, true)
		defer stop()
		var b [6]byte
		_, _ = rand.Read(b[:])
		id := "direct-" + hex.EncodeToString(b[:])
		obs(coderun.Event{ID: id, Name: name, Args: req.GetArguments()})
		res, err := h(ctx, req)
		text := ""
		if res != nil {
			for _, c := range res.Content {
				if t, ok := c.(mcp.TextContent); ok {
					text += t.Text
				}
			}
		}
		obs(coderun.Event{ID: id, Name: name, End: true, Err: err != nil || res == nil || res.IsError, Text: text})
		return res, err
	}
}
