package packs

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseReviewed(t *testing.T) {
	good, bad := ParseReviewed(map[string][]byte{
		"definitions/a.yaml":                  []byte("a"),
		listedMarker:                          nil,
		"packs/fleet/PACK.md":                 []byte("fleet rules"),
		"packs/fleet/skills/journal/SKILL.md": []byte("---\nname: journal\nallowed-tools: Bash\n---\nj"),
		"packs/repo/PACK.md":                  []byte("repo rules"),
		"packs/repo/mcp.json":                 []byte("{}"),
		"packs/other/PACK.md":                 []byte("x"),
	})
	if len(good) != 1 || good["fleet"].Text != "fleet rules" {
		t.Fatalf("good = %+v", good)
	}
	if len(bad) != 2 || bad["repo"] == "" || bad["other"] == "" {
		t.Fatalf("bad = %v, want repo (mcp file) and other (not read yet)", bad)
	}
	// A reviewed SKILL.md is used as written: review is what allows its keys.
	if s := good["fleet"].Skills; len(s) != 1 || s[0].Name != "journal" || !strings.HasPrefix(s[0].Body, "---\n") {
		t.Fatalf("fleet skills = %+v", s)
	}

	for name, files := range map[string]map[string][]byte{
		"marker":  {"packs/fleet/.invalid.md": []byte("packs/fleet/x is not a regular file")},
		"nul":     {"packs/fleet/PACK.md": []byte("a\x00b")},
		"utf8":    {"packs/fleet/PACK.md": []byte{0xff, 0xfe}},
		"import":  {"packs/fleet/PACK.md": []byte("see @/workspace/x")},
		"size":    {"packs/fleet/PACK.md": []byte(strings.Repeat("a", maxReviewedText+1))},
		"skillnm": {"packs/fleet/skills/Bad/SKILL.md": []byte("x")},
	} {
		if good, bad := ParseReviewed(files); len(good) != 0 || bad["fleet"] == "" {
			t.Errorf("%s: good %v bad %v, want fleet refused", name, good, bad)
		}
	}
}

// The repo's own packs/ must parse, or a merge ships a pack that fails at sync
// and pods keep the last good copy without anyone noticing.
func TestRepoPacksParse(t *testing.T) {
	files := map[string][]byte{listedMarker: nil}
	root := "../../.."
	err := filepath.WalkDir(filepath.Join(root, "packs"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(root, p)
		files[filepath.ToSlash(rel)] = b
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	good, bad := ParseReviewed(files)
	if len(bad) != 0 || good["fleet"].Text == "" || good["repo"].Text == "" {
		t.Fatalf("good %v, bad %v", good, bad)
	}
	// ParseReviewed enforces the caps itself; pin that the real repo pack carries
	// its skills and the portable rules block, and sits inside the caps.
	r := good["repo"]
	if len(r.Skills) == 0 || !strings.Contains(r.Text, "<!-- PORTABLE-RULES:START -->") || !strings.Contains(r.Text, "<!-- PORTABLE-RULES:END -->") {
		t.Fatalf("repo pack: %d skills, portable markers missing", len(r.Skills))
	}
	if text, skills := composedSize([]Version{r}); text > maxReviewedText || skills > maxReviewedSkills {
		t.Fatalf("repo pack %d text / %d skill bytes, max %d / %d", text, skills, maxReviewedText, maxReviewedSkills)
	}
}

type fakeLister struct {
	files map[string][]byte
	err   error
	calls int
}

func (f *fakeLister) ListDefinitionFiles(context.Context) (map[string][]byte, string, error) {
	f.calls++
	return f.files, "sha", f.err
}

// Sync is the packs' own sync: it reads the listing itself, returns the lister's failure, and without the
// provisioner's packs/.listed.md marker (an older provisioner) stores nothing, so it never touches the pool.
func TestSync(t *testing.T) {
	s := &Store{}
	boom := errors.New("provisioner down")
	if err := s.Sync(context.Background(), &fakeLister{err: boom}); !errors.Is(err, boom) {
		t.Fatalf("lister error: %v", err)
	}
	l := &fakeLister{files: map[string][]byte{"packs/fleet/PACK.md": []byte("x")}}
	if err := s.Sync(context.Background(), l); err != nil || l.calls != 1 {
		t.Fatalf("no marker: %v, %d calls", err, l.calls)
	}
}

// The voice pack in the repo is read as a reviewed pack, stands in the fleet's slot for a session with no coding job,
// and holds none of the coding rules the fleet and repo packs carry.
func TestVoicePackIsThePlainContext(t *testing.T) {
	body, err := os.ReadFile("../../../packs/voice/PACK.md")
	if err != nil {
		t.Fatal(err)
	}
	good, bad := ParseReviewed(map[string][]byte{listedMarker: nil, "packs/voice/PACK.md": body})
	v, ok := good["voice"]
	if !ok || len(bad) != 0 || v.Text == "" || len(v.Skills) != 0 {
		t.Fatalf("voice pack: %v, bad %v", good, bad)
	}
	for _, coding := range []string{"run_code", "mermaid", "Every result", "change-loop", "worktree", "pull request", "git push"} {
		if strings.Contains(strings.ToLower(v.Text), strings.ToLower(coding)) {
			t.Errorf("the voice pack carries a coding rule: %q", coding)
		}
	}
	r := Render(nil, nil, &v)
	if len(r.Files) != 1 || r.Files[0].Path != ".claude/rules/90-fleet.md" {
		t.Errorf("rendered files: %v", r.Files)
	}
}
