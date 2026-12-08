package coderun

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Relay hands a script's built-in calls (bash, read, write, edit, grep, glob)
// to the worker and carries its answer back (ADR-0090 §2b). The sidecar never
// runs them: the worker decides with its own permission gate and executes in
// its own container (ADR-0048 §6). The worker long-polls Next over the local
// API and posts each answer to Resolve.
//
// The local API is unauthenticated loopback: anything in the pod, the agent's
// own Bash included, can take a call and answer it. That gives the agent
// nothing it lacks (it could run the call itself), so no gate decision ever
// depends on a relay answer: the sidecar only learns a built-in's output.
type Relay struct {
	calls chan Call
	mu    sync.Mutex
	open  map[string]chan Answer
	// Pickup is how long a call waits for a worker to take it.
	Pickup time.Duration
}

// Call is one forwarded tool call, in Claude Code's own tool and input shape.
type Call struct {
	ID    string         `json:"id"`
	Tool  string         `json:"tool"`
	Input map[string]any `json:"input"`
}

// Answer is the worker's reply: the tool's text, or why it did not run.
type Answer struct {
	Text  string `json:"text"`
	Error string `json:"error"`
}

// Worker is the sidecar's one relay: one worker per pod.
var Worker = NewRelay()

func NewRelay() *Relay {
	return &Relay{calls: make(chan Call), open: map[string]chan Answer{}, Pickup: 10 * time.Second}
}

// Do sends c to the worker and waits for its answer, up to ctx.
func (r *Relay) Do(ctx context.Context, c Call) (string, error) {
	var b [12]byte
	_, _ = rand.Read(b[:])
	c.ID = hex.EncodeToString(b[:])
	ch := make(chan Answer, 1)
	r.mu.Lock()
	r.open[c.ID] = ch
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.open, c.ID)
		r.mu.Unlock()
	}()
	pickup := time.NewTimer(r.Pickup)
	defer pickup.Stop()
	select {
	case r.calls <- c:
	case <-pickup.C:
		return "", errors.New("no worker is taking script tool calls; do this outside the script")
	case <-ctx.Done():
		return "", fmt.Errorf("wall-time limit before the worker took the call")
	}
	select {
	case a := <-ch:
		if a.Error != "" {
			return "", errors.New(a.Error)
		}
		return a.Text, nil
	case <-ctx.Done():
		return "", fmt.Errorf("wall-time limit while the worker ran the call")
	}
}

// Next waits for the next call, up to ctx.
func (r *Relay) Next(ctx context.Context) (Call, bool) {
	select {
	case c := <-r.calls:
		return c, true
	case <-ctx.Done():
		return Call{}, false
	}
}

// Resolve delivers the answer to call id; false when no run waits for it.
func (r *Relay) Resolve(id string, a Answer) bool {
	r.mu.Lock()
	ch, ok := r.open[id]
	r.mu.Unlock()
	if ok {
		select {
		case ch <- a:
		default:
			return false
		}
	}
	return ok
}
