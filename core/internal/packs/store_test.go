//go:build integration

package packs

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
)

func TestStore_VersionsAttachRender(t *testing.T) {
	pool := dbtest.NewPool(t)
	s := NewStore(pool)
	ctx := context.Background()

	if _, err := pool.Exec(ctx, `INSERT INTO repos (name, url, github_id) VALUES ('wedding', 'https://github.com/o/wedding-2026', 42), ('legacy', 'https://github.com/o/legacy', NULL)`); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(ctx, "style", "platform-admins"); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(ctx, "repo", "platform-admins"); err == nil {
		t.Fatal("Create took the reserved name repo")
	}
	if err := s.Create(ctx, "style", "platform-admins"); !errors.Is(err, ErrExists) {
		t.Fatalf("second Create = %v, want ErrExists", err)
	}
	for _, text := range []string{"v1", "v2"} {
		if _, err := s.SaveVersion(ctx, Version{Pack: "style", Text: text}, "admin"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SaveVersion(ctx, Version{Pack: "style", Text: "@/proc/self/environ"}, "admin"); err == nil {
		t.Fatal("SaveVersion accepted an @ import")
	}
	if _, err := s.SaveVersion(ctx, Version{Pack: "nope"}, "admin"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SaveVersion unknown pack = %v, want ErrNotFound", err)
	}

	if err := s.Attach(ctx, KindRepo, "wedding", "style", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.Attach(ctx, KindRepo, "legacy", "style", "admin"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Attach to a repo without github_id = %v, want ErrNotFound", err)
	}

	// The attachment follows the GitHub id through an override rename.
	if _, err := pool.Exec(ctx, `UPDATE repos SET name = 'wedding-2026' WHERE name = 'wedding'`); err != nil {
		t.Fatal(err)
	}
	r, err := s.RenderContext(ctx, KindRepo, "wedding-2026")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Files) != 1 || r.Files[0].Body != "v2" || r.Versions[0] != "style@2" {
		t.Fatalf("RenderContext = %+v, want style@2", r)
	}

	// A session still on the old name renders without the repo's packs.
	r, err = s.RenderContext(ctx, KindRepo, "wedding")
	if err != nil || len(r.Files) != 0 || len(r.Skipped) != 1 {
		t.Fatalf("RenderContext old name = %+v, %v", r, err)
	}

	// Attaching past the composed cap is refused, and leaves nothing behind.
	if err := s.Create(ctx, "big", "platform-admins"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"big", "style"} {
		if _, err := s.SaveVersion(ctx, Version{Pack: p, Text: strings.Repeat("x", MaxText/2+1)}, "admin"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Attach(ctx, KindDefinition, "dev-notes", "style", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.Attach(ctx, KindDefinition, "dev-notes", "big", "admin"); err == nil {
		t.Fatal("Attach over the cap succeeded")
	}
	// A bigger version of an attached pack is refused when it overflows a target.
	if err := s.Detach(ctx, KindRepo, "wedding-2026", "style"); err != nil {
		t.Fatal(err)
	}
	if err := s.Attach(ctx, KindRepo, "wedding-2026", "big", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(ctx, "tiny", "platform-admins"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveVersion(ctx, Version{Pack: "tiny", Text: "t"}, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.Attach(ctx, KindRepo, "wedding-2026", "tiny", "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveVersion(ctx, Version{Pack: "big", Text: strings.Repeat("y", MaxText)}, "admin"); err == nil {
		t.Fatal("SaveVersion pushed an attached target over the cap")
	}
	if err := s.Detach(ctx, KindRepo, "wedding-2026", "big"); err != nil {
		t.Fatal(err)
	}
	r, _ = s.RenderContext(ctx, KindDefinition, "dev-notes")
	if len(r.Versions) != 1 {
		t.Fatalf("after a refused Attach, Versions = %v", r.Versions)
	}

	if err := s.Detach(ctx, KindDefinition, "dev-notes", "style"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "style"); err != nil {
		t.Fatal(err)
	}
	list, err := s.List(ctx)
	if err != nil || len(list) != 2 || list[0].Name != "big" || list[0].Latest != 1 {
		t.Fatalf("List = %+v, %v", list, err)
	}
}

func TestStore_ReviewedPacks(t *testing.T) {
	pool := dbtest.NewPool(t)
	s := NewStore(pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO repos (name, url, github_id) VALUES ('wedding', 'https://github.com/o/wedding-2026', 42)`); err != nil {
		t.Fatal(err)
	}
	paths := func(r Rendered) string {
		var p []string
		for _, f := range r.Files {
			p = append(p, f.Path)
		}
		return strings.Join(p, ",")
	}

	files := map[string][]byte{
		"definitions/a.yaml":  []byte("a"),
		listedMarker:          nil,
		"packs/fleet/PACK.md": []byte("fleet rules"),
		"packs/repo/PACK.md":  []byte("repo rules"),
	}
	if bad := s.SyncReviewed(ctx, files, "1111111aaaa"); len(bad) != 0 {
		t.Fatal(bad)
	}
	r, err := s.RenderContext(ctx, KindRepo, "wedding")
	if err != nil || paths(r) != ".claude/rules/80-repo.md,.claude/rules/90-fleet.md" {
		t.Fatalf("repo render = %v, %v", paths(r), err)
	}
	if got := strings.Join(r.Versions, ","); got != "reviewed:fleet@1111111,reviewed:repo@1111111" {
		t.Fatalf("Versions = %s", got)
	}
	r, err = s.RenderContext(ctx, KindDefinition, "dev-notes")
	if err != nil || paths(r) != ".claude/rules/90-fleet.md" {
		t.Fatalf("definition render = %v, %v (no repo pack on a definition)", paths(r), err)
	}

	// A session with no coding job gets the voice pack in the fleet's slot, no repo pack, and its own live packs.
	files["packs/voice/PACK.md"] = []byte("voice rules")
	if bad := s.SyncReviewed(ctx, files, "1111111aaaa"); len(bad) != 0 {
		t.Fatal(bad)
	}
	if r, err = s.RenderPlainContext(ctx, KindRepo, "wedding"); err != nil || paths(r) != ".claude/rules/90-fleet.md" || strings.Join(r.Versions, ",") != "reviewed:voice@1111111" {
		t.Fatalf("plain render = %v %v, %v", paths(r), r.Versions, err)
	}
	if r, err = s.RenderContext(ctx, KindRepo, "wedding"); err != nil || paths(r) != ".claude/rules/80-repo.md,.claude/rules/90-fleet.md" {
		t.Fatalf("a coding render changed: %v, %v", paths(r), err)
	}
	delete(files, "packs/voice/PACK.md")
	if bad := s.SyncReviewed(ctx, files, "1111111aaaa"); len(bad) != 0 {
		t.Fatal(bad)
	}

	// An unchanged pack keeps its sha across a new release commit.
	if bad := s.SyncReviewed(ctx, files, "2222222bbbb"); len(bad) != 0 {
		t.Fatal(bad)
	}
	if r, _ = s.RenderContext(ctx, KindRepo, "wedding"); strings.Join(r.Versions, ",") != "reviewed:fleet@1111111,reviewed:repo@1111111" {
		t.Fatalf("an unchanged pack moved: %v", r.Versions)
	}

	// No marker (an older provisioner): nothing changes.
	if bad := s.SyncReviewed(ctx, map[string][]byte{"definitions/a.yaml": []byte("a")}, "3333333cccc"); len(bad) != 0 {
		t.Fatal(bad)
	}
	if r, _ = s.RenderContext(ctx, KindRepo, "wedding"); len(r.Files) != 2 {
		t.Fatalf("an older provisioner's listing dropped the reviewed packs: %v", paths(r))
	}

	// A broken fleet pack keeps its last good content and says why; a pack
	// gone from a marked listing is removed.
	broken := map[string][]byte{listedMarker: nil, "packs/fleet/PACK.md": []byte("new"), "packs/fleet/run.sh": []byte("x")}
	if bad := s.SyncReviewed(ctx, broken, "4444444dddd"); len(bad) != 1 {
		t.Fatalf("bad = %v", bad)
	}
	r, _ = s.RenderContext(ctx, KindRepo, "wedding")
	if paths(r) != ".claude/rules/90-fleet.md" || r.Files[0].Body != "fleet rules" || len(r.Skipped) != 1 || !strings.Contains(r.Skipped[0], "run.sh") {
		t.Fatalf("after a broken sync: %v %+v %v", paths(r), r.Files, r.Skipped)
	}
	// Past staleAfter the note says stale as well.
	if _, err := pool.Exec(ctx, `UPDATE reviewed_packs SET synced_at = now() - interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	if r, _ = s.RenderContext(ctx, KindDefinition, "dev-notes"); len(r.Skipped) != 2 || !strings.Contains(r.Skipped[1], "stale") {
		t.Fatalf("Skipped = %v", r.Skipped)
	}

	// The cap check at attach counts the reviewed bytes too.
	if _, err := pool.Exec(ctx, `UPDATE reviewed_packs SET text = repeat('f', $1) WHERE name = 'fleet'`, MaxText-10); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(ctx, "style", "platform-admins"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveVersion(ctx, Version{Pack: "style", Text: strings.Repeat("s", 20)}, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.Attach(ctx, KindDefinition, "dev-notes", "style", "admin"); err == nil {
		t.Fatal("Attach ignored the reviewed fleet pack's bytes")
	}
	if err := s.Create(ctx, "fleet", "platform-admins"); err == nil {
		t.Fatal("Create took a reviewed name")
	}
}

// A repo that left the fleet is listed as "#<github id>", and that is what
// the console sends back to detach it.
func TestStore_DetachOrphanedRepo(t *testing.T) {
	pool := dbtest.NewPool(t)
	s := NewStore(pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO repos (name, url, github_id) VALUES ('gone', 'https://github.com/o/gone', 4242)`); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(ctx, "style", "platform-admins"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveVersion(ctx, Version{Pack: "style", Text: "x"}, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.Attach(ctx, KindRepo, "gone", "style", "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM repos WHERE name = 'gone'`); err != nil {
		t.Fatal(err)
	}
	list, err := s.List(ctx)
	if err != nil || len(list) != 1 || len(list[0].Attachments) != 1 || list[0].Attachments[0].Target != "#4242" {
		t.Fatalf("List = %+v, %v", list, err)
	}
	if err := s.Detach(ctx, KindRepo, "#4242", "style"); err != nil {
		t.Fatalf("Detach orphan: %v", err)
	}
}

// AllTargets reaches every target of its kind, current and future, and a
// pack attached both ways renders once.
func TestStore_AllTargets(t *testing.T) {
	pool := dbtest.NewPool(t)
	s := NewStore(pool)
	ctx := context.Background()

	if _, err := pool.Exec(ctx, `INSERT INTO repos (name, url, github_id) VALUES ('a', 'https://github.com/o/a', 1), ('b', 'https://github.com/o/b', 2)`); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"skills", "local"} {
		if err := s.Create(ctx, name, "platform-admins"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SaveVersion(ctx, Version{Pack: name, Text: name}, "admin"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Attach(ctx, KindRepo, AllTargets, "skills", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.Attach(ctx, KindRepo, "a", "skills", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.Attach(ctx, KindRepo, "a", "local", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.Attach(ctx, KindDefinition, AllTargets, "skills", "admin"); err != nil {
		t.Fatalf("a definition wildcard needs no agent_definitions row: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO repos (name, url, github_id) VALUES ('later', 'https://github.com/o/later', 3)`); err != nil {
		t.Fatal(err)
	}
	for repo, want := range map[string][]string{"a": {"local", "skills"}, "b": {"skills"}, "later": {"skills"}} {
		live, err := latest(ctx, pool, KindRepo, mustTarget(t, s, repo))
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, v := range live {
			got = append(got, v.Pack)
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s renders %v, want %v", repo, got, want)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO repos (name, url, github_id) VALUES ('noid', 'https://github.com/o/noid', NULL)`); err != nil {
		t.Fatal(err)
	}
	if r, err := s.RenderContext(ctx, KindRepo, "noid"); err != nil || len(r.Versions) == 0 || !strings.Contains(strings.Join(r.Versions, ","), "skills@") {
		t.Errorf("a repo with no GitHub id rendered %+v, %v; want the wildcard pack", r.Versions, err)
	}
	if live, err := latest(ctx, pool, KindDefinition, "dev-notes"); err != nil || len(live) != 1 {
		t.Errorf("definition got %v, %v; want the wildcard pack", live, err)
	}

	// A wildcard save is checked against every target that composes with it.
	big := strings.Repeat("x", MaxText/2+1)
	if _, err := s.SaveVersion(ctx, Version{Pack: "local", Text: big}, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveVersion(ctx, Version{Pack: "skills", Text: big}, "admin"); !errors.Is(err, ErrInvalid) {
		t.Errorf("wildcard save over repo a's cap = %v, want ErrInvalid", err)
	}

	packs, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range packs {
		for _, a := range p.Attachments {
			if strings.HasPrefix(a.Target, "#") {
				t.Errorf("%s lists %s/%s", p.Name, a.Kind, a.Target)
			}
		}
	}
	if err := s.Detach(ctx, KindRepo, AllTargets, "skills"); err != nil {
		t.Fatal(err)
	}
}

func mustTarget(t *testing.T, s *Store, repo string) string {
	t.Helper()
	id, err := targetID(context.Background(), s.pool, KindRepo, repo)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
