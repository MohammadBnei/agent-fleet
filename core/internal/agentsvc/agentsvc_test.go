package agentsvc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/auth"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
	"github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1/agentfleetv1connect"
)

// A new RPC cannot ship unauthorized: every method in the proto has a row.
func TestAuthzTable_CoversEveryMethod(t *testing.T) {
	methods := agentfleetv1.File_agentfleet_v1_agent_proto.Services().ByName("AgentService").Methods()
	for i := 0; i < methods.Len(); i++ {
		proc := "/agentfleet.v1.AgentService/" + string(methods.Get(i).Name())
		if _, ok := table[proc]; !ok {
			t.Errorf("%s has no authz row", proc)
		}
	}
	if len(table) != methods.Len() {
		t.Errorf("table has %d rows for %d methods", len(table), methods.Len())
	}
}

func TestAllowed(t *testing.T) {
	member := Principal{Member: &auth.Identity{Sub: "s"}}
	client := Principal{Client: "bridge"}
	for _, c := range []struct {
		proc string
		p    Principal
		want bool
	}{
		{agentfleetv1connect.AgentServiceGetStatusProcedure, member, true},
		{agentfleetv1connect.AgentServiceGetStatusProcedure, client, true},
		{agentfleetv1connect.AgentServiceOpenProcedure, member, false},
		{agentfleetv1connect.AgentServiceOpenProcedure, client, true},
		{agentfleetv1connect.AgentServiceInvokeProcedure, member, false},
		{agentfleetv1connect.AgentServiceInvokeProcedure, client, true},
		{agentfleetv1connect.AgentServiceWaitForResultProcedure, member, false},
		{agentfleetv1connect.AgentServiceWaitForResultProcedure, client, true},
		{"/agentfleet.v1.AgentService/Nope", member, false},
		{agentfleetv1connect.AgentServiceGetStatusProcedure, Principal{}, false},
	} {
		if got := allowed(c.proc, c.p); got != c.want {
			t.Errorf("allowed(%s, %+v) = %v, want %v", c.proc, c.p, got, c.want)
		}
	}
}

// The member listener over a real Connect handler: no identity or no sub is
// Unauthenticated, a client-only method is PermissionDenied, and
func TestMemberListener(t *testing.T) {
	srv := probe{}
	var id *auth.Identity
	// Stands in for auth's ConnectInterceptor, which sets the identity.
	setID := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if id != nil {
				ctx = auth.WithIdentity(ctx, *id)
			}
			return next(ctx, req)
		}
	})
	path, h := agentfleetv1connect.NewAgentServiceHandler(srv, connect.WithInterceptors(setID, MemberInterceptor("https://fleet.bnei.dev", nil)))
	mux := http.NewServeMux()
	mux.Handle(path, h)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	c := agentfleetv1connect.NewAgentServiceClient(hs.Client(), hs.URL)
	ctx := context.Background()
	list := func() ([]string, error) {
		_, err := c.GetStatus(ctx, connect.NewRequest(&agentfleetv1.GetStatusRequest{}))
		return nil, err
	}

	if _, err := list(); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Errorf("no identity: %v", err)
	}
	id = &auth.Identity{Email: "old@bnei.dev", Groups: []string{"shared-notes"}}
	if _, err := list(); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Errorf("empty sub: %v", err)
	}
	id = &auth.Identity{Sub: "m1", Groups: []string{"shared-notes"}}
	if got, err := list(); err != nil || len(got) != 0 {
		t.Errorf("member: %v, %v", got, err)
	}
	id = &auth.Identity{Sub: "a1", Groups: []string{auth.RequiredGroup}}
	if got, err := list(); err != nil || len(got) != 0 {
		t.Errorf("admin: %v, %v", got, err)
	}
	if _, err := c.Open(ctx, connect.NewRequest(&agentfleetv1.OpenRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("member Open: %v", err)
	}
}

// Only the console's own origin reaches AgentService as a member: an origin nobody lists is refused (the islands
// that once embedded one are gone, ADR-0091 step 12).
func TestOriginFence(t *testing.T) {
	srv := probe{}
	var id auth.Identity
	setID := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			return next(auth.WithIdentity(ctx, id), req)
		}
	})
	path, h := agentfleetv1connect.NewAgentServiceHandler(srv, connect.WithInterceptors(setID, MemberInterceptor("https://fleet.bnei.dev", nil)))
	mux := http.NewServeMux()
	mux.Handle(path, h)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	c := agentfleetv1connect.NewAgentServiceClient(hs.Client(), hs.URL)
	list := func(origin string) ([]string, error) {
		req := connect.NewRequest(&agentfleetv1.GetStatusRequest{})
		if origin != "" {
			req.Header().Set("Origin", origin)
		}
		_, err := c.GetStatus(context.Background(), req)
		return nil, err
	}
	id = auth.Identity{Sub: "m", Groups: []string{"shared-notes"}}
	if got, err := list(""); err != nil || len(got) != 0 {
		t.Errorf("member, console: %v", got)
	}
	for _, o := range []string{"https://opus.bnei.dev", "https://evil.example", "null"} {
		if _, err := list(o); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("origin %q: %v", o, err)
		}
	}
	id = auth.Identity{Sub: "a", Groups: []string{auth.RequiredGroup}}
	if got, err := list("https://fleet.bnei.dev"); err != nil || len(got) != 0 {
		t.Errorf("admin, console: %v", got)
	}
}

// With the gate off (FLEET_AUTH_DISABLED=1) every call is the dev identity, and a dev origin passes as the
// console's own: admin rights, so a local page sees every definition. Any other origin is still refused.
func TestDevIdentityAndOrigins(t *testing.T) {
	srv := probe{}
	dev := auth.DevInterceptor(auth.Identity{Sub: "dev", Email: "dev@localhost", Groups: []string{auth.RequiredGroup}})
	path, h := agentfleetv1connect.NewAgentServiceHandler(srv, connect.WithInterceptors(dev,
		MemberInterceptor("", nil, "http://127.0.0.1:7410")))
	mux := http.NewServeMux()
	mux.Handle(path, h)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	c := agentfleetv1connect.NewAgentServiceClient(hs.Client(), hs.URL)
	list := func(origin string) (int, error) {
		req := connect.NewRequest(&agentfleetv1.GetStatusRequest{})
		if origin != "" {
			req.Header().Set("Origin", origin)
		}
		_, err := c.GetStatus(context.Background(), req)
		return 0, err
	}
	for _, o := range []string{"", "http://127.0.0.1:7410"} {
		if n, err := list(o); err != nil || n != 0 {
			t.Errorf("dev identity, origin %q: %d definitions, %v; want none (retired)", o, n, err)
		}
	}
	for _, o := range []string{"http://127.0.0.1:7411", "http://localhost:7410", "null"} {
		if _, err := list(o); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("origin %q: %v; want PermissionDenied", o, err)
		}
	}
}

// A surface (docs/adr/0082 §7) calls the deck's four card calls, nothing else.
func TestAllowed_Surface(t *testing.T) {
	surface := Principal{Member: &auth.Identity{Sub: "a", Groups: []string{auth.RequiredGroup}}, Origin: "https://game.bnei.dev", Surface: true}
	for proc := range table {
		want := slices.Contains(surfaceCalls, proc)
		if got := allowed(proc, surface); got != want {
			t.Errorf("surface %s: %v, want %v", proc, got, want)
		}
	}
}

// An admin origin is a surface, even when a definition embeds it; its
// principal keeps the Origin.
func TestMemberInterceptor_Surface(t *testing.T) {
	game := "https://game.bnei.dev"
	m := MemberInterceptor("https://fleet.bnei.dev", []string{game}).(memberAuth)
	ctx := auth.WithIdentity(context.Background(), auth.Identity{Sub: "a"})
	h := http.Header{"Origin": {game}}
	ctx, err := m.principal(ctx, agentfleetv1connect.AgentServiceListDecisionsProcedure, h)
	if p, _ := FromContext(ctx); err != nil || !p.Surface || p.Origin != game {
		t.Errorf("surface principal: %+v, %v", p, err)
	}
	if _, err := m.principal(auth.WithIdentity(context.Background(), auth.Identity{Sub: "a"}), agentfleetv1connect.AgentServiceGetStatusProcedure, h); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("surface GetStatus: %v", err)
	}
}

// probe answers GetStatus with nothing, so the listener tests reach the interceptors without a store.
type probe struct {
	agentfleetv1connect.UnimplementedAgentServiceHandler
}

func (probe) GetStatus(context.Context, *connect.Request[agentfleetv1.GetStatusRequest]) (*connect.Response[agentfleetv1.GetStatusResponse], error) {
	return connect.NewResponse(&agentfleetv1.GetStatusResponse{}), nil
}
