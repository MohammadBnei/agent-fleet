//go:build integration

package agentsvc

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/dashboard"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// noWarm is the console without its provisioner: the warm is recorded, not
// run, and archiving skips the pod teardown.
type noWarm struct {
	*dashboard.Server
	store   *sessions.Store
	warms   []string
	warmErr error // refuses every warm when set
}

func (n *noWarm) ArchiveSession(ctx context.Context, req *connect.Request[agentfleetv1.ArchiveSessionRequest]) (*connect.Response[agentfleetv1.ArchiveSessionResponse], error) {
	return connect.NewResponse(&agentfleetv1.ArchiveSessionResponse{}), n.store.Archive(ctx, req.Msg.GetSessionId())
}

// ArchiveStoppedSession skips the pod teardown too.
func (n *noWarm) ArchiveStoppedSession(ctx context.Context, id string) error {
	if err := n.store.ArchiveStopped(ctx, id); err != nil {
		if errors.Is(err, sessions.ErrNotArchivable) {
			return connect.NewError(connect.CodeFailedPrecondition, err)
		}
		return err
	}
	return nil
}

func (n *noWarm) WarmIfIdle(_ context.Context, id string) (string, error) {
	if n.warmErr != nil {
		return "", n.warmErr
	}
	n.warms = append(n.warms, id)
	return "pod", nil
}

func (n *noWarm) WarmForAppend(ctx context.Context, id string) (string, func(), error) {
	p, err := n.WarmIfIdle(ctx, id)
	return p, func() {}, err
}

func (n *noWarm) WarmForAnswer(ctx context.Context, id string) (string, func(), error) {
	return n.WarmForAppend(ctx, id)
}
