package coreserver

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"

	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
)

var errSpecNotApplied = status.Error(codes.FailedPrecondition, "worker has not applied the definition spec (docs/adr/0066 §8)")

// agentSpecOf is a session's AgentSpec and its sha, both nil/"" for a repo
// session (docs/adr/0067 §4). Built from the pinned row on every call, never
// cached: the sha GetSession hands out and the one the gate below compares
// against are then the same computation, and a restarted core needs no state.
func (s *Server) agentSpecOf(ctx context.Context, sessionID string) (*agentfleetv1.AgentSpec, string, error) {
	// A role session (docs/adr/0091 §7) returns the spec and sha stored at create: never recomputed, so a release
	// that changes a preset leaves a live session's sha as it was, and the gate keeps comparing against it.
	switch role, raw, sha, err := s.sessions.RoleSpec(ctx, sessionID); {
	case errors.Is(err, sessions.ErrNotFound):
		return nil, "", status.Errorf(codes.NotFound, "session %s not found", sessionID)
	case err != nil:
		return nil, "", err
	case role != "":
		spec := &agentfleetv1.AgentSpec{}
		if err := protojson.Unmarshal(raw, spec); err != nil {
			return nil, "", fmt.Errorf("stored spec of %s: %w", sessionID, err)
		}
		return spec, sha, nil
	}
	return nil, "", nil
}

// requireSpecApplied is the gate of docs/adr/0066 §8: a definition session
// gets no transcript entry until its worker echoes the sha of the spec core
// would hand it NOW. Stateless, so it survives a core restart, and an older
// worker, which sends no sha, receives nothing whoever warmed it.
//
// Keyed on the session rather than the caller: auth.go binds both methods to
// the caller's own session, so a definition session is only ever reached by
// its definition lease, and a stray path that skipped the interceptor still
// fails closed. A repo session costs one row read per call.
func (s *Server) requireSpecApplied(ctx context.Context, sessionID, applied string) error {
	// ponytail: a Server built without a session store (the transcript-only
	// unit tests) has no pinned definition row to gate against. cmd/core and
	// the auth interceptor always have one.
	if s.sessions == nil {
		return nil
	}
	_, want, err := s.agentSpecOf(ctx, sessionID)
	if err != nil {
		return err
	}
	if want != "" && applied != want {
		return errSpecNotApplied
	}
	return nil
}
