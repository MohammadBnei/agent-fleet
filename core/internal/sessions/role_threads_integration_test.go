//go:build integration

package sessions

import (
	"context"
	"os"
	"testing"

	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
)

// Migration 000050 (docs/adr/0091): a role thread is one open row per (invoker, role, repo, key); a row with owner,
// invoker and thread_key still needs a definition or a role; the down and up apply again.
func TestRoleThreadsMigration(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	s := NewStore(pool)
	mk := func(p CreateParams) error {
		p.TrustSet, p.Owner, p.Visibility, p.Lifecycle, p.Invoker = "AB", "client:bot", "private", "resident", "bot"
		_, err := s.Create(ctx, p)
		return err
	}
	role := CreateParams{Repo: "agent-fleet", ThreadKey: "k", Role: "dev", AgentSpec: []byte("{}"), AgentSpecSHA: "sha"}
	if err := mk(role); err != nil {
		t.Fatalf("a role thread: %v", err)
	}
	if err := mk(role); err == nil {
		t.Fatal("a second open thread on (invoker, role, repo, key) must violate the unique index")
	}
	other := role
	other.Repo = "wird"
	if err := mk(other); err != nil {
		t.Fatalf("another repo is another thread: %v", err)
	}
	if err := mk(CreateParams{Repo: "agent-fleet", ThreadKey: "k"}); err == nil {
		t.Fatal("owner, invoker and thread_key with neither definition nor role must violate the check")
	}
	if got, err := s.OpenRoleThread(ctx, "bot", "dev", "wird", "k"); err != nil || got == nil || got.Repo != "wird" {
		t.Fatalf("OpenRoleThread: %+v %v", got, err)
	}
	if got, err := s.OpenRoleThread(ctx, "bot", "dev", "nowhere", "k"); err != nil || got != nil {
		t.Fatalf("OpenRoleThread on nothing: %+v %v", got, err)
	}
	for _, f := range []string{"down", "up"} {
		b, err := os.ReadFile("../../../db/migrations/000050_role_threads." + f + ".sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(b)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
}
