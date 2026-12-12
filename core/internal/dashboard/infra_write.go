package dashboard

import (
	"context"
	"errors"
	"log/slog"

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
