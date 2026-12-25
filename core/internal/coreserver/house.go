package coreserver

import (
	"context"
	"log/slog"

	"github.com/MohammadBnei/agent-fleet/core/internal/house"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
)

// houseFor is the page a session that does no coding job reads at the start of a conversation (GetSession is read at
// every pod start, so it is fresh again each time a pod takes the talk up on another day). A repos read that fails
// leaves the page out: the session talks without it, and the console shows nothing wrong.
func (s *Server) houseFor(ctx context.Context, t *sessions.Session) string {
	if s.repos == nil {
		return ""
	}
	list, err := s.repos.List(ctx)
	if err != nil {
		slog.WarnContext(ctx, "coreserver: the house page is left out", "sessionId", t.ID, "error", err)
		return ""
	}
	rs := make([]house.Repo, 0, len(list))
	for _, r := range list {
		rs = append(rs, house.Repo{Name: r.Name, Description: r.Description, Active: r.Active})
	}
	return house.Render(rs, house.Self{Character: deref(t.Character), SessionID: t.ID, Release: t.FleetVersion, Owner: deref(t.StartedBy)})
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
