//go:build integration

package dashboard

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// failingLatest fails only LatestSeq, the one read a warm makes after its reservation.
type failingLatest struct{ transcript.Store }

func (failingLatest) LatestSeq(context.Context, string) (int64, error) {
	return 0, errors.New("db gone")
}

// A read that fails after ReserveSlot releases the slot at once: no pod is created,
// the lease is cleared and the phase leaves PROVISIONING, so the cap is not held
// until the startup-stall sweep.
func TestWarm_FailedCursorReadReleasesTheSlot(t *testing.T) {
	ctx := context.Background()
	s, prov, store, _ := newServerPool(t)
	id := newRole(t, store)
	s.transcr = failingLatest{s.transcr}

	if _, err := s.WarmIfIdle(ctx, id); err == nil {
		t.Fatal("warm succeeded with a failing cursor read")
	}
	if n := prov.createCount(); n != 0 {
		t.Fatalf("creates = %d, want none", n)
	}
	got, err := store.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.LeaseID != "" {
		t.Errorf("lease still held: %q", got.LeaseID)
	}
	if got.PodPhase == nil || *got.PodPhase != agentfleetv1.PodPhase_POD_PHASE_CRASHED.String() ||
		got.PodMessage == nil || !strings.Contains(*got.PodMessage, "db gone") {
		t.Errorf("phase %v message %v, want CRASHED with the cause", got.PodPhase, got.PodMessage)
	}
}
