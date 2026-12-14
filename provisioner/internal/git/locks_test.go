package git

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestClearStaleLocks(t *testing.T) {
	repo := t.TempDir()
	old := time.Now().Add(-2 * staleLockAge)
	files := map[string]time.Time{
		".git/refs/remotes/origin/deploy.lock": old,
		".git/index.lock":                      old,
		".git/refs/heads/fresh.lock":           time.Now(),
		".git/refs/heads/main":                 old,
		".git/objects/ab/old.lock":             old,
	}
	for rel, mt := range files {
		p := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	clearStaleLocks(repo)
	gone := map[string]bool{".git/refs/remotes/origin/deploy.lock": true, ".git/index.lock": true}
	for rel := range files {
		_, err := os.Stat(filepath.Join(repo, rel))
		if gone[rel] != os.IsNotExist(err) {
			t.Errorf("%s: removed=%v, want %v", rel, os.IsNotExist(err), gone[rel])
		}
	}
}

func TestEnsureRepoFetched_ClearsAStaleRefLock(t *testing.T) {
	m := NewManager(t.TempDir())
	ctx := context.Background()
	origin := newOriginRepo(t)
	if _, err := m.EnsureRepoCloned(ctx, "r", origin); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(m.repoPath("r"), ".git/refs/remotes/origin/main.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * staleLockAge)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	tip := commitIn(t, origin)
	if err := m.EnsureRepoFetched(ctx, "r", origin); err != nil {
		t.Fatal(err)
	}
	if got := m.originHead(ctx, m.repoPath("r")); got != tip {
		t.Fatalf("origin/HEAD %s, want %s", got, tip)
	}
}
