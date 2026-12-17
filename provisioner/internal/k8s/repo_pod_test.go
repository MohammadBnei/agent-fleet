package k8s

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// repoSpec is a repo pod behind its owner's vault (docs/adr/0075 §7).
func repoSpec() WorkerPodSpec {
	return WorkerPodSpec{
		SessionID: "task-1", Repo: "dream-analyst", RepoURL: "https://github.com/o/dream-analyst.git", BaseBranch: "main",
		LeaseID:   "lease-1",
		RepoVault: &RepoVault{Vault: "owner-o", ProxyURL: testProxyURL, DeadlineSeconds: 1800, VaultLabel: "task-1.1", GitAuthorName: "ukubi", GitAuthorEmail: "ukubi@bnei.dev"},
	}
}

const testProxyURL = "http://av_sess_x:owner-o@agent-vault.agent-vault.svc.cluster.local:14322"

func createJob(t *testing.T, spec WorkerPodSpec) *batchv1.Job {
	t.Helper()
	t.Setenv("GH_TOKEN", "gh-token")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "oauth-token")
	c := newTestClient()
	c.CoreGRPCAddr = "agent-fleet-core.agent-fleet.svc.cluster.local:9090"
	ctx := context.Background()
	if err := c.CreateWorkerPod(ctx, spec); err != nil {
		t.Fatalf("CreateWorkerPod: %v", err)
	}
	job, err := c.Core.BatchV1().Jobs("agent-fleet").Get(ctx, WorkerResourceName(spec.SessionID), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func container(t *testing.T, job *batchv1.Job, name string) corev1.Container {
	t.Helper()
	ps := job.Spec.Template.Spec
	for _, c := range append(append([]corev1.Container{}, ps.InitContainers...), ps.Containers...) {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no container %q", name)
	return corev1.Container{}
}

func TestJobPhase_DeadlineExceeded(t *testing.T) {
	for reason, want := range map[string]string{"DeadlineExceeded": "DeadlineExceeded", "BackoffLimitExceeded": "Failed"} {
		job := &batchv1.Job{Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: "True", Reason: reason}}}}
		if got := jobPhase(job); got != want {
			t.Errorf("%s: %q, want %q", reason, got, want)
		}
	}
}

func TestEnsureVaultCA_UpsertOnlyOnChange(t *testing.T) {
	c := newTestClient()
	ctx := context.Background()
	for _, pem := range []string{"a", "a", "b"} {
		if err := c.EnsureVaultCA(ctx, []byte(pem)); err != nil {
			t.Fatal(err)
		}
	}
	cm, err := c.Core.CoreV1().ConfigMaps("agent-fleet").Get(ctx, VaultCAConfigMap, metav1.GetOptions{})
	if err != nil || cm.Data["ca.pem"] != "b" {
		t.Fatalf("%v %v", cm, err)
	}
	var writes int
	for _, a := range c.Core.(*fake.Clientset).Actions() {
		if a.GetResource().Resource == "configmaps" && (a.GetVerb() == "create" || a.GetVerb() == "update") {
			writes++
		}
	}
	if writes != 2 {
		t.Errorf("%d writes, want create + one update", writes)
	}
}

// Two first warms race: the loser's create gets AlreadyExists, a stale update
// gets Conflict. Both re-read and succeed instead of refusing the warm.
func TestEnsureVaultCA_ConcurrentWarms(t *testing.T) {
	c := newTestClient()
	cs := c.Core.(*fake.Clientset)
	ctx := context.Background()
	gr := schema.GroupResource{Resource: "configmaps"}
	created, conflicted := false, false
	cs.PrependReactor("create", "configmaps", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if created {
			return false, nil, nil
		}
		created = true
		_ = cs.Tracker().Add(a.(k8stesting.CreateAction).GetObject()) // the other warm won
		return true, nil, apierrors.NewAlreadyExists(gr, VaultCAConfigMap)
	})
	cs.PrependReactor("update", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if conflicted {
			return false, nil, nil
		}
		conflicted = true
		return true, nil, apierrors.NewConflict(gr, VaultCAConfigMap, nil)
	})
	for _, pem := range []string{"a", "b"} {
		if err := c.EnsureVaultCA(ctx, []byte(pem)); err != nil {
			t.Fatalf("%s: %v", pem, err)
		}
	}
	if cm, err := cs.CoreV1().ConfigMaps("agent-fleet").Get(ctx, VaultCAConfigMap, metav1.GetOptions{}); err != nil || cm.Data["ca.pem"] != "b" {
		t.Fatalf("%v %v", cm, err)
	}
}

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// The clone script, EXECUTED against real git (a string assertion
// on a fake clientset proves nothing about a shell script). Fixture: the
// remote advances main and gains a branch after the cache was cloned, the
// cache fetches (as EnsureRepoFetched does), and the cache's LOCAL main stays
// stale. The workspace must start on the remote-tracking tip, with no remote
// contact of its own.
func TestCloneScript_RunsAgainstTheCacheOnly(t *testing.T) {
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	gitT(t, root, "init", "--bare", "-b", "main", remote)
	seed := filepath.Join(root, "seed")
	gitT(t, root, "clone", remote, seed)
	gitT(t, seed, "commit", "--allow-empty", "-m", "a")
	gitT(t, seed, "push", "origin", "main")

	cache := filepath.Join(root, "repo-cache", "dream-analyst")
	gitT(t, root, "clone", remote, cache)
	gitT(t, seed, "commit", "--allow-empty", "-m", "b")
	gitT(t, seed, "push", "origin", "main")
	gitT(t, seed, "checkout", "-b", "feat")
	gitT(t, seed, "commit", "--allow-empty", "-m", "f")
	gitT(t, seed, "push", "origin", "feat")
	gitT(t, cache, "fetch", "origin")
	if gitT(t, cache, "rev-parse", "main") == gitT(t, cache, "rev-parse", "origin/main") {
		t.Fatal("fixture: the cache's local main must be stale")
	}

	for _, base := range []string{"main", "feat"} {
		t.Run(base, func(t *testing.T) {
			spec := repoSpec()
			spec.BaseBranch = base
			ws := filepath.Join(t.TempDir(), "workspace")
			run := func() {
				if out, err := runCloneScript(t, root, spec, ws); err != nil {
					t.Fatalf("clone script: %v: %s", err, out)
				}
			}
			run()
			if got, want := gitT(t, ws, "rev-parse", "HEAD"), gitT(t, cache, "rev-parse", "origin/"+base); got != want {
				t.Errorf("HEAD %s, want the cache's origin/%s %s", got, base, want)
			}
			// origin/* is the cache's remote-tracking view, not its frozen
			// local branches: no phantom "ahead N" on a clean checkout.
			for _, b := range []string{"main", "feat"} {
				if got, want := gitT(t, ws, "rev-parse", "origin/"+b), gitT(t, cache, "rev-parse", "origin/"+b); got != want {
					t.Errorf("workspace origin/%s %s, want the cache's %s", b, got, want)
				}
			}
			if got := gitT(t, ws, "rev-list", "--count", "origin/"+base+"..HEAD"); got != "0" {
				t.Errorf("HEAD is %s ahead of origin/%s on a fresh clone", got, base)
			}
			if got := gitT(t, ws, "rev-parse", "--abbrev-ref", "HEAD"); got != base {
				t.Errorf("branch %q, want %q", got, base)
			}
			if got := gitT(t, ws, "remote", "get-url", "origin"); got != spec.RepoURL {
				t.Errorf("origin %q, want the real URL", got)
			}
			gitT(t, ws, "status")
			gitT(t, ws, "log", "-1")
			// A warm re-runs it: the finished tree, work included, is left alone.
			if err := os.WriteFile(filepath.Join(ws, "work.txt"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			run()
			if _, err := os.Stat(filepath.Join(ws, "work.txt")); err != nil {
				t.Fatalf("a warm touched a finished workspace: %v", err)
			}
		})
	}

	// A clone that died part-way is never accepted, and the next warm starts
	// over. A run that failed (a missing base) or was killed (OOM, eviction,
	// SIGKILL: no trap runs) leaves a .git with no checkout, or checked-out
	// files, and no marker.
	spec := repoSpec()
	spec.BaseBranch = "missing"
	ws := filepath.Join(t.TempDir(), "workspace")
	for i := range 2 {
		if out, err := runCloneScript(t, root, spec, ws); err == nil {
			t.Fatalf("run %d: a missing base succeeded: %s", i, out)
		}
	}
	killed := filepath.Join(t.TempDir(), "workspace")
	gitT(t, root, "clone", "--no-checkout", cache, killed)
	if err := os.WriteFile(filepath.Join(killed, "half-written"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	spec.BaseBranch = "main"
	for _, w := range []string{ws, killed} {
		if out, err := runCloneScript(t, root, spec, w); err != nil {
			t.Fatalf("%s: a warm after a partial clone: %v: %s", w, err, out)
		}
		if got, want := gitT(t, w, "rev-parse", "HEAD"), gitT(t, cache, "rev-parse", "origin/main"); got != want {
			t.Errorf("%s: HEAD %s, want %s", w, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(killed, "half-written")); !os.IsNotExist(err) {
		t.Errorf("the partial tree was not wiped: %v", err)
	}
}

// runCloneScript runs spec's clone script against root's cache,
// into ws. The script writes global config, kept in a temp HOME, and gets no
// network: a remote contact would hit the real GitHub URL.
func runCloneScript(t *testing.T, root string, spec WorkerPodSpec, ws string) ([]byte, error) {
	t.Helper()
	script := container(t, createJob(t, spec), "clone").Command[2]
	script = strings.ReplaceAll(script, "/repo-cache", filepath.Join(root, "repo-cache"))
	script = strings.ReplaceAll(script, sessionWorkdir, ws)
	home := t.TempDir()
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append(os.Environ(), "HOME="+home, "GIT_CONFIG_GLOBAL="+filepath.Join(home, ".gitconfig"), "GIT_CONFIG_NOSYSTEM=1",
		"GIT_ALLOW_PROTOCOL=file")
	return cmd.CombinedOutput()
}
