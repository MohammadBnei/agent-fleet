package dashboard

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/errkeys"
	"github.com/MohammadBnei/agent-fleet/core/internal/metrics"
	"github.com/MohammadBnei/agent-fleet/core/internal/switches"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// The owner's infra-write switch (docs/adr/0091 §2, ruling 2026-12-12). ON, the default: a write-trust session
// may push and merge on infra-bootstrap. OFF: every pod on it gets the read vault and its work lands as a PR.
// Core reads it at each warm and tells the provisioner (CreateWorkerPodRequest.infra_read_only); a running pod
// keeps the token it was minted.

// switchStore is *switches.Store, as an interface so the rules test against a fake.
type switchStore interface {
	Get(ctx context.Context, name string, def bool) (bool, error)
	Set(ctx context.Context, name string, on, def bool, by string) (bool, error)
}

// SetSwitches installs the store. Without it the switch reads ON and SetInfraWrite answers Unavailable.
func (s *Server) SetSwitches(st switchStore) { s.switches = st }

// infraReadOnly is true when the switch is OFF. A failed read fails closed (read-only): the owner turned this
// on as a fail-safe, and a warm that cannot read it is no place to guess.
func (s *Server) infraReadOnly(ctx context.Context) bool {
	if s.switches == nil {
		return false
	}
	on, err := s.switches.Get(ctx, switches.InfraWrite, true)
	if err != nil {
		slog.ErrorContext(ctx, "dashboard infra-write switch unreadable, treating it as OFF", "error", err)
		metrics.InfraWriteOn.Set(0)
		return true
	}
	metrics.InfraWriteOn.Set(b2f(on))
	return !on
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// SeedInfraWriteGauge sets the metric from the stored switch at startup, so it is present before any flip.
func (s *Server) SeedInfraWriteGauge(ctx context.Context) {
	if s.switches == nil {
		metrics.InfraWriteOn.Set(1)
		return
	}
	s.infraReadOnly(ctx)
}

// SetInfraWrite flips the switch. Admin-only like every method of this service.
func (s *Server) SetInfraWrite(ctx context.Context, req *connect.Request[agentfleetv1.SetInfraWriteRequest]) (*connect.Response[agentfleetv1.SetInfraWriteResponse], error) {
	if s.switches == nil {
		return nil, errkeys.Connect(connect.CodeUnavailable, errkeys.KeyInternal, errors.New("fleet switches are not configured"))
	}
	on := req.Msg.GetEnabled()
	changed, err := s.switches.Set(ctx, switches.InfraWrite, on, true, who(ctx))
	if err != nil {
		slog.ErrorContext(ctx, "dashboard SetInfraWrite", "error", err)
		return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}
	metrics.InfraWriteOn.Set(b2f(on))
	if !on && s.sessions != nil && s.e2e != nil {
		// Fail-safe takes effect now: a live write pod holds a write token until it ends.
		s.endInfraWriters(ctx, s.sessions, s.e2e, s.sends.lock)
	}
	if changed {
		to := "off"
		if on {
			to = "on"
		}
		metrics.InfraWriteFlips.WithLabelValues(to).Inc()
	}
	slog.InfoContext(ctx, "dashboard SetInfraWrite", "enabled", on, "changed", changed, "by", who(ctx))
	return connect.NewResponse(&agentfleetv1.SetInfraWriteResponse{}), nil
}

// infraRepo is the repo the switch guards, by its name in the repos table.
const infraRepo = "infra-bootstrap"

type infraSessions interface {
	switchSessions
	LiveWriteSessions(ctx context.Context, repo string) ([]string, error)
}

// endInfraWriters takes down every live write pod on infra-bootstrap, so each re-warms on its next wake with the
// read vault, and logs how many ended. lock is the per-session send lock (nil in tests). A failure is logged and
// the rest go on: a pod left up keeps its token only until its own idle end.
func (s *Server) endInfraWriters(ctx context.Context, sess infraSessions, pods podRunner, lock func(context.Context, string) (func(), error)) int {
	ids, err := sess.LiveWriteSessions(ctx, infraRepo)
	if err != nil {
		slog.ErrorContext(ctx, "dashboard SetInfraWrite: listing write pods", "error", err)
		return 0
	}
	w := &modelSwitcher{sessions: sess, pods: pods, poll: time.Second, waitMax: time.Minute}
	ended := 0
	for _, id := range ids {
		release := func() {}
		if lock != nil {
			if release, err = lock(ctx, id); err != nil {
				slog.ErrorContext(ctx, "dashboard SetInfraWrite: locking a session", "sessionId", id, "error", err)
				continue
			}
		}
		err := w.takeDown(ctx, id, "stopped: the infra-write switch went off")
		release()
		if err != nil {
			slog.ErrorContext(ctx, "dashboard SetInfraWrite: ending a write pod", "sessionId", id, "error", err)
			continue
		}
		ended++
	}
	slog.InfoContext(ctx, "dashboard SetInfraWrite: write pods on infra-bootstrap ended", "ended", ended, "of", len(ids))
	return ended
}
