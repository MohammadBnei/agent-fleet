package agentsvc

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// ADR-0091 step 12: Open and Invoke refuse any definition name, whatever its lifecycle, and name role and repo as the
// replacement. Nothing is claimed or created (the Server has no store: reaching one panics).
func TestDefinitionIsRefusedByOpenAndInvoke(t *testing.T) {
	s := &Server{}
	client := withPrincipal(context.Background(), Principal{Client: "bot"})
	check := func(what string, err error) {
		t.Helper()
		if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "role and repo") {
			t.Errorf("%s: %v, want InvalidArgument naming role and repo", what, err)
		}
	}
	_, err := s.Open(client, connect.NewRequest(&agentfleetv1.OpenRequest{Definition: "ops", ThreadKey: "k", IdempotencyKey: "i",
		Message: "hi", Visibility: "private", Lifecycle: "resident", Wake: true}))
	check("Open", err)
	_, err = s.Invoke(client, connect.NewRequest(&agentfleetv1.InvokeRequest{Definition: "ops", Input: "x", IdempotencyKey: "i"}))
	check("Invoke", err)
}
