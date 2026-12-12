//go:build integration

package agentsvc

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/MohammadBnei/agent-fleet/core/internal/dashboard"
	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
	"github.com/MohammadBnei/agent-fleet/core/internal/decisions"
	"github.com/MohammadBnei/agent-fleet/core/internal/definitions"
	"github.com/MohammadBnei/agent-fleet/core/internal/metrics"
	"github.com/MohammadBnei/agent-fleet/core/internal/repos"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// docs/adr/0091 step 5a: Invoke names its actor. A claimable one runs BC, any other AB (never an error), a missing
// one BC with the missing-actor count up, and the actor is part of the request's identity.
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
	s := &Server{definitions: fakeHeads{{Name: "d", SHA: "sha1", Effective: spec}}, dash: dash, sessions: store, transcr: transcr, hub: dashboard.NewHub()}
	bot := withPrincipal(ctx, Principal{Client: "bot"})

	invoke := func(key, actor string) (string, error) {
		r, err := s.Invoke(bot, connect.NewRequest(&agentfleetv1.InvokeRequest{Definition: "d", Input: "go", IdempotencyKey: key, Actor: actor}))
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
	missing := func() float64 { return testutil.ToFloat64(metrics.InvokeMissingActor.WithLabelValues("bot")) }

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
	if missing() != 0 {
		t.Fatalf("named actors counted as missing: %v", missing())
	}
	id, err := invoke("k-none", "")
	if err != nil || setOf(id) != "BC" || missing() != 1 {
		t.Fatalf("missing actor: %q %v missing=%v", id, err, missing())
	}
	// The same key with another actor is another request.
	if _, err := invoke("k-guest", "MohammadBnei"); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("same key, other actor: %v", err)
	}
	if _, err := invoke("k-long", strings.Repeat("a", maxActor+1)); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("long actor: %v", err)
	}
}
