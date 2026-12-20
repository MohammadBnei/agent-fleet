//go:build integration

package sessions

import (
	"context"
	"testing"
	"time"
)

// resumeCrashed hands each listed session and its turn to the hook; a failing hook is not fatal.
func TestResumeCrashedCallsHook(t *testing.T) {
	ctx := context.Background()
	store, _, create := endRunsFixture(t)
	id := create("resident")
	if err := store.SetPodPhase(ctx, id, "POD_PHASE_CRASHED", CrashedJobMessage); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE sessions SET agent_session_id = 'sdk' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	loop := NewLoop(store, &fakeProvisioner{}, time.Minute, time.Minute, time.Hour, 14*24*time.Hour, time.Minute)
	loop.resumeCrashed(ctx) // unset: no-op
	calls := map[string]int64{}
	loop.SetAutoResume(func(_ context.Context, sid string, seq int64) error {
		calls[sid] = seq
		return context.DeadlineExceeded
	})
	loop.resumeCrashed(ctx)
	if seq, ok := calls[id]; !ok || seq != 0 || len(calls) != 1 {
		t.Fatalf("hook calls %v, want {%s: 0}", calls, id)
	}
}
