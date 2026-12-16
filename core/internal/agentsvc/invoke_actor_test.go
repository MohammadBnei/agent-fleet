//go:build integration

package agentsvc

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/MohammadBnei/agent-fleet/core/internal/dashboard"
	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
	"github.com/MohammadBnei/agent-fleet/core/internal/decisions"
	"github.com/MohammadBnei/agent-fleet/core/internal/definitions"
	"github.com/MohammadBnei/agent-fleet/core/internal/repos"
	"github.com/MohammadBnei/agent-fleet/core/internal/roles"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// docs/adr/0091 step 5a: Invoke names its actor. A claimable one runs BC, any other AB (never an error), a missing
// one AB too (step 5c), and the actor is part of the request's identity.
func TestInvoke_Actor(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := sessions.NewStore(pool)
	transcr := transcript.NewPostgresStore(pool, decisions.OnAppend)
	if _, err := pool.Exec(ctx, `INSERT INTO repos (name, url) VALUES ('notes', 'https://example.invalid/notes.git')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO agent_definitions (name, sha, spec, effective, valid) VALUES ('d', 'sha1', '{}', '{}', true)`); err != nil {
		t.Fatal(err)
	}
	spec := &definitions.Spec{
		Invokers:  []string{"bot"},
		Workspace: &definitions.Workspace{Kind: "repo", Repo: "notes"},
		Model:     &definitions.Model{Default: "claude-opus-5", Allow: []string{"claude-opus-5"}},
		Mode:      &definitions.Mode{Default: "auto", Allow: []string{"auto"}},
		Lifecycle: &definitions.AllowList{Allow: []string{"single-shot"}},
	}
	testClients = []definitions.Client{{Name: "bot", Spec: definitions.ClientSpec{Actors: definitions.AllowList{Allow: []string{"MohammadBnei"}}, Definitions: []string{"d"}}}}
	t.Cleanup(func() { testClients = nil })
	dash := &noWarm{store: store, Server: dashboard.NewServer(store, nil, transcr, nil, repos.NewStore(pool), nil, nil, nil, sessions.Caps{MaxLive: 5}, nil, nil, nil, "test", "")}
	dash.Server.SetGatewayModels(true)
	s := &Server{definitions: fakeHeads{{Name: "d", SHA: "sha1", Effective: spec}}, dash: dash, opener: dash, sessions: store, transcr: transcr, hub: dashboard.NewHub()}
	bot := withPrincipal(ctx, Principal{Client: "bot"})

	invoke := func(key, actor string) (string, error) {
		r, err := s.Invoke(bot, connect.NewRequest(&agentfleetv1.InvokeRequest{Role: "dev", Repo: "notes", Input: "go", IdempotencyKey: key, Actor: actor}))
		if err != nil {
			return "", err
		}
		return r.Msg.GetThreadId(), nil
	}
	setOf := func(id string) string {
		th, err := store.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return th.TrustSet
	}

	for _, c := range []struct{ name, actor, want string }{
		{"owner", "MohammadBnei", "BC"},
		{"guest", "stranger", "AB"},
	} {
		id, err := invoke("k-"+c.name, c.actor)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := setOf(id); got != c.want {
			t.Errorf("%s actor: set %q, want %q", c.name, got, c.want)
		}
	}
	// Step 5c: no actor runs AB. The provisioner writes only with C (repoReadOnly), so AB gets the fleet-read vault.
	id, err := invoke("k-none", "")
	if err != nil || setOf(id) != "AB" || sessions.HoldsTrust(setOf(id), "C") {
		t.Fatalf("missing actor: %q %v set=%q", id, err, setOf(id))
	}
	// The same key with another actor is another request.
	if _, err := invoke("k-guest", "MohammadBnei"); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("same key, other actor: %v", err)
	}
	if _, err := invoke("k-long", strings.Repeat("a", maxActor+1)); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("long actor: %v", err)
	}
	// F5: requestSHA joins with NUL, so a NUL in the actor or input is refused.
	if _, err := invoke("k-nul", "a\x00b"); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("NUL actor: %v", err)
	}
	if _, err := s.Invoke(bot, connect.NewRequest(&agentfleetv1.InvokeRequest{Role: "dev", Repo: "notes", Input: "g\x00o", IdempotencyKey: "k-nul2", Actor: "MohammadBnei"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("NUL input: %v", err)
	}

	// F4: a pending claim pointing at a BC thread is not reused by an AB run of the same request.
	m := &agentfleetv1.InvokeRequest{Role: "dev", Repo: "notes", Input: "go", IdempotencyKey: "k-reuse", Actor: "stranger"}
	rspec, rsha, err := roles.Spec("dev", "notes", "", "BC", "single-shot")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := protojson.Marshal(rspec)
	if err != nil {
		t.Fatal(err)
	}
	bc, err := store.Create(ctx, sessions.CreateParams{Repo: "notes", Role: "dev", AgentSpec: raw, AgentSpecSHA: rsha, Owner: "client:bot",
		Visibility: "private", Lifecycle: "single-shot", Invoker: "bot", TrustSet: "BC"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimRequest(ctx, "client:bot", "k-reuse", invokeHashes(m)[0]); err != nil {
		t.Fatal(err)
	}
	if err := store.PointClaim(ctx, "client:bot", "k-reuse", bc); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Invoke(bot, connect.NewRequest(m)); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("AB retry of a BC thread's claim: %v", err)
	}
}
