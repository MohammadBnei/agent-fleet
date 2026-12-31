package coreserver

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/MohammadBnei/agent-fleet/core/internal/bridgeclient"
	"github.com/MohammadBnei/agent-fleet/core/internal/events"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// PublishFunc is dispatch.Publish bound to its pool and bridge client,
// injected like warm: the publish rules live with the dispatcher, which
// reads what they write.
type PublishFunc func(ctx context.Context, sessionID, definition, typ, subject, text, key string) (id string, trusted bool, hops int32, err error)

// publisherKey is the name a session publishes under: its definition or character name, role@repo for a role
// session, or console@repo for one with no preset (docs/adr/0091 §4), taken from the stored row, never the text.
func publisherKey(t *sessions.Session) string {
	if n := t.StandingName(); n != "" {
		return n // a characters row publishes under its own name, as a definition does (docs/adr/0091 step 6b-2)
	}
	if t.Role == nil {
		return "console@" + t.Repo // a session with no preset (docs/adr/0091 §1)
	}
	return *t.Role + "@" + t.Repo
}

func (s *Server) SetPublishFunc(f PublishFunc) { s.publish = f }

// PublishEvent hands work to whoever owns or subscribes to the event
// (docs/adr/0078 §8). Only a session whose preset grants publish_event may
// call it — its own pinned spec, or the console preset for a session with none
// (docs/adr/0091 §1). The tool is registered in every sidecar, so this check,
// not the worker's, is the grant.
func (s *Server) PublishEvent(ctx context.Context, req *agentfleetv1.PublishEventRequest) (*agentfleetv1.PublishEventResponse, error) {
	if s.publish == nil {
		return nil, status.Error(codes.Unavailable, "the event bridge is not wired")
	}
	t, err := s.sessions.Get(ctx, req.GetSessionId())
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "session %s: %v", req.GetSessionId(), err)
	}
	if err := s.mayReach(ctx, req.GetSessionId(), "publish_event"); err != nil {
		return nil, err
	}
	s.noteEffect(ctx, req.GetSessionId(), req.GetIdempotencyKey())
	id, trusted, hops, err := s.publish(ctx, req.GetSessionId(), publisherKey(t), req.GetType(), req.GetSubject(), req.GetText(), req.GetIdempotencyKey())
	switch {
	case errors.Is(err, events.ErrPublishRefused):
		return nil, status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, bridgeclient.ErrNotConfigured):
		return nil, status.Error(codes.Unavailable, err.Error())
	case err != nil:
		return nil, status.Errorf(codes.Unavailable, "publish: %v", err)
	}
	return &agentfleetv1.PublishEventResponse{Id: id, Trusted: trusted, Hops: hops}, nil
}
