package mcpserver

import (
	"context"
	"sync"
)

// A tool can have a longer answer for the record of a call than for the model: view_logs cuts a line at 500 characters
// for the model's context, while a find keeps the whole line. The tool offers the longer text to the box on its context,
// and the observer that records the call takes it. A call's box belongs to one run or one direct call, whose calls are
// sequential.
type wholeBox struct {
	mu   sync.Mutex
	text string
}

type wholeKey struct{}

func withWholeBox(ctx context.Context, b *wholeBox) context.Context {
	return context.WithValue(ctx, wholeKey{}, b)
}

// offerWhole is the tool's side: text is the whole-line answer, "" when the model's answer already is whole.
func offerWhole(ctx context.Context, text string) {
	if b, _ := ctx.Value(wholeKey{}).(*wholeBox); b != nil && text != "" {
		b.mu.Lock()
		b.text = text
		b.mu.Unlock()
	}
}

// take returns the offered text once and clears it.
func (b *wholeBox) take() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.text
	b.text = ""
	return t
}
