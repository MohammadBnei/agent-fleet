//go:build integration

package dashboard

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/errkeys"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// Definitions are retired (docs/adr/0091 step 12): the console lists none and cannot create one.
func TestDefinitionsAreRetired(t *testing.T) {
	ctx := context.Background()
	s, _, _ := newServer(t)
	res, err := s.ListDefinitions(ctx, connect.NewRequest(&agentfleetv1.ListDefinitionsRequest{}))
	if err != nil || len(res.Msg.GetDefinitions()) != 0 {
		t.Fatalf("ListDefinitions = %v, %v; want empty", res, err)
	}
	name := "dev-dream-analyst"
	_, err = s.CreateSession(ctx, connect.NewRequest(&agentfleetv1.CreateSessionRequest{Definition: &name}))
	if code(err) != connect.CodeNotFound || errkeys.Of(err) != errkeys.KeyDefinitionUnavailable {
		t.Fatalf("CreateSession on a definition: %v, want NotFound %s", err, errkeys.KeyDefinitionUnavailable)
	}
}
