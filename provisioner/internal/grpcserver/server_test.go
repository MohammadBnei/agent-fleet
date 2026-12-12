package grpcserver

import (
	"context"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"

	"github.com/MohammadBnei/agent-fleet/provisioner/internal/git"
	"github.com/MohammadBnei/agent-fleet/provisioner/internal/github"
	"github.com/MohammadBnei/agent-fleet/provisioner/internal/k8s"
	"github.com/MohammadBnei/agent-fleet/provisioner/internal/vault/vaulttest"
)

// newFakeK8sClient has the definition egress lock in place (docs/adr/0065 §5).
func newFakeK8sClient() *k8s.Client {
	scheme := runtime.NewScheme()
	ingressRouteGVR := schema.GroupVersionResource{Group: "traefik.io", Version: "v1alpha1", Resource: "ingressroutes"}
	listKinds := map[schema.GroupVersionResource]string{
		ingressRouteGVR: "IngressRouteList",
	}
	lock := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cilium.io/v2", "kind": "CiliumNetworkPolicy",
		"metadata": map[string]any{"name": k8s.EgressLockName, "namespace": "agent-fleet"},
	}}
	return &k8s.Client{
		Core:         fake.NewSimpleClientset(),
		Dynamic:      dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, listKinds, lock),
		Namespace:    "agent-fleet",
		WorkerImage:  "registry.bnei.lan:5000/agent-fleet-worker:latest",
		SidecarImage: "registry.bnei.lan:5000/agent-fleet-sidecar:latest",
		WorkspacePVC: "agent-fleet-workspace",
	}
}

type fakeEventReporter struct {
	events []*agentfleetv1.PodEvent
}

func (f *fakeEventReporter) ReportEvent(ctx context.Context, event *agentfleetv1.PodEvent) {
	f.events = append(f.events, event)
}

// newTestOriginRepo creates a real local git repo (a commit on "main") to
// clone from — same "real temp git repo, no mocking" convention
// worker/src/git.test.ts already used for this exact kind of logic.
//
// It sits at .../MohammadBnei/origin: a repo warm reads its owner vault from
// the URL's owner segment (docs/adr/0075 §7).
func newTestOriginRepo(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "MohammadBnei", "origin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@test.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@test.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	run("add", "README.md")
	run("commit", "-m", "init")
	return dir
}

// newTestServer leaves fleetSharedRepoURL empty — SyncFleetShared is
// disabled, so existing tests that don't care about it don't need a real
// git origin. TestCreateWorkerPod_SyncsFleetShared below builds its own
// Server with a real one.
func newTestServer(t *testing.T) (*Server, *k8s.Client, *fakeEventReporter) {
	t.Helper()
	k8sc := newFakeK8sClient()
	gitMgr := git.NewManager(t.TempDir())
	reporter := &fakeEventReporter{}
	s := New(k8sc, gitMgr, reporter, nil, "e2e.bnei.dev", "", "", "test")
	withRepoVault(t, s)
	return s, k8sc, reporter
}

// fakeApp stands in for the App ukubi-fleet: one owner, a fixed token.
type fakeApp struct {
	token  string
	err    error
	posted []github.Review
	post   func(github.Review) (github.Posted, error)
	prs    []string
	prErr  error

	issues   []string
	issueErr error
}

func (f *fakeApp) OpenPR(_ context.Context, owner, repo, branch, headSHA, title, _ string) (string, error) {
	f.prs = append(f.prs, owner+"/"+repo+" "+branch+" "+headSHA+" "+title)
	return "https://x/pull/1", f.prErr
}

func (f *fakeApp) CreateIssue(_ context.Context, owner, repo, title, _ string) (string, error) {
	f.issues = append(f.issues, owner+"/"+repo+" "+title)
	return "https://x/issues/1", f.issueErr
}

func (f *fakeApp) PostReview(_ context.Context, r github.Review) (github.Posted, error) {
	f.posted = append(f.posted, r)
	if f.post == nil {
		return github.Posted{}, nil
	}
	return f.post(r)
}

func (f *fakeApp) ListRepos(context.Context) ([]github.Repo, error) { return nil, nil }
func (f *fakeApp) Token(context.Context, string, string, bool) (string, error) {
	return "", nil
}
func (f *fakeApp) Owners(context.Context) ([]string, error) { return []string{"MohammadBnei"}, nil }
func (f *fakeApp) OwnerToken(_ context.Context, _ string, readOnly bool) (string, error) {
	if readOnly && f.err == nil {
		return "ro-" + f.token, nil
	}
	return f.token, f.err
}

// withRepoVault gives s what a repo warm needs (docs/adr/0075 §7): a fake
// vault with the model token, and a fake App minting the owner token.
func withRepoVault(t *testing.T, s *Server) *vaulttest.Server {
	t.Helper()
	f := withVault(t, s, map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "oauth"})
	s.SetForge(&fakeApp{token: "ghs-owner"}, "github.com")
	s.SetGitIdentity("ukubi", "ukubi@bnei.dev")
	return f
}

func TestCreateWorkerPod_ClonesAndCreatesPod(t *testing.T) {
	s, k8sc, reporter := newTestServer(t)
	ctx := context.Background()
	origin := newTestOriginRepo(t)

	resp, err := s.CreateWorkerPod(ctx, &agentfleetv1.CreateWorkerPodRequest{
		SessionId: "task-1", Repo: "dream-analyst", RepoUrl: origin, BaseBranch: "main",
	})
	if err != nil {
		t.Fatalf("CreateWorkerPod: %v", err)
	}
	if resp.GetPodName() != k8s.WorkerResourceName("task-1") {
		t.Errorf("unexpected pod name: %s", resp.GetPodName())
	}

	// Worker sessions are batch/v1.Jobs now (reliability-findings.md #11),
	// not bare Pods — GetWorkerJob is the existence check that actually
	// applies here.
	if _, exists, err := k8sc.GetWorkerJob(ctx, "task-1"); err != nil || !exists {
		t.Fatalf("expected the worker job to exist: exists=%v err=%v", exists, err)
	}

	sawScheduled := false
	for _, e := range reporter.events {
		if e.GetPhase() == agentfleetv1.PodPhase_POD_PHASE_SCHEDULED {
			sawScheduled = true
		}
	}
	if !sawScheduled {
		t.Errorf("expected a SCHEDULED pod event to be reported, got %+v", reporter.events)
	}
}

// A pod name alone told core nothing about what that pod is running, so the
// console could not answer "which build is this session on?" — the reason
// CreateWorkerPodResponse grew the two image refs. They must be the images the
// spec actually got, including the repo's own override, not the fleet defaults
// echoed back.
func TestCreateWorkerPod_ReportsTheImagesThePodGot(t *testing.T) {
	const repoImage = "registry.example.test/some-repo-toolchain:v9"

	for _, tc := range []struct {
		name       string
		reqImage   string
		wantWorker string
	}{
		{name: "repo override", reqImage: repoImage, wantWorker: repoImage},
		{name: "fleet default", reqImage: "", wantWorker: "registry.bnei.lan:5000/agent-fleet-worker:latest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := newTestServer(t)
			origin := newTestOriginRepo(t)

			resp, err := s.CreateWorkerPod(context.Background(), &agentfleetv1.CreateWorkerPodRequest{
				SessionId: "task-img", Repo: "dream-analyst", RepoUrl: origin, BaseBranch: "main",
				Image: tc.reqImage,
			})
			if err != nil {
				t.Fatalf("CreateWorkerPod: %v", err)
			}
			if got := resp.GetWorkerImage(); got != tc.wantWorker {
				t.Errorf("worker image = %q, want %q", got, tc.wantWorker)
			}
			// The sidecar is fleet-owned and a repo image must never reach it.
			if got := resp.GetSidecarImage(); got != "registry.bnei.lan:5000/agent-fleet-sidecar:latest" {
				t.Errorf("sidecar image = %q, want the fleet's own", got)
			}
		})
	}
}

// GetVersion is what the dashboard's topology poll asks on every tick, so it
// must stay a pure read of process-local config — no Kubernetes call, nothing
// that can fail.
func TestGetVersion_ReportsTheBuildAndTheDefaultImages(t *testing.T) {
	s, _, _ := newTestServer(t)

	resp, err := s.GetVersion(context.Background(), &agentfleetv1.GetVersionRequest{})
	if err != nil {
		t.Fatalf("GetVersion: %v", err)
	}
	if resp.GetVersion() != "test" {
		t.Errorf("version = %q, want the value New was constructed with", resp.GetVersion())
	}
	// The defaults, i.e. what a NEW session gets — never a repo override,
	// which is per-session and has no meaning here.
	if resp.GetWorkerImage() != "registry.bnei.lan:5000/agent-fleet-worker:latest" {
		t.Errorf("worker image = %q, want the fleet default", resp.GetWorkerImage())
	}
	if resp.GetSidecarImage() != "registry.bnei.lan:5000/agent-fleet-sidecar:latest" {
		t.Errorf("sidecar image = %q, want the fleet default", resp.GetSidecarImage())
	}
}

// TestCreateWorkerPod_SyncsFleetShared covers docs/adr/0032's wiring: a
// dispatch with a configured fleetSharedRepoURL must sync it into
// claudeHomeDir before the pod is created — this is the whole reason a
// worker's settingSources: ["user"] later finds anything there.
func TestCreateWorkerPod_SyncsFleetShared(t *testing.T) {
	k8sc := newFakeK8sClient()
	gitMgr := git.NewManager(t.TempDir())
	reporter := &fakeEventReporter{}
	claudeHome := filepath.Join(t.TempDir(), "claude-home")

	fleetSharedOrigin := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = fleetSharedOrigin
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@test.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@test.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-b", "main")
	// fleetSharedRepoURL is a whole monorepo in practice (config's default
	// points at this same repo) — content lives under a fleet-shared/
	// subdirectory, not the clone root (git.Manager.SyncFleetShared descends
	// into it; a flat repo-root fixture masked a real bug caught live via
	// kind-local, see git_test.go's newFleetSharedOriginRepo).
	if err := os.MkdirAll(filepath.Join(fleetSharedOrigin, "fleet-shared"), 0o755); err != nil {
		t.Fatalf("mkdir fleet-shared: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fleetSharedOrigin, "fleet-shared", "CLAUDE.md"), []byte("fleet context"), 0o644); err != nil {
		t.Fatalf("write CLAUDE.md: %v", err)
	}
	run("add", ".")
	run("commit", "-m", "init")

	s := New(k8sc, gitMgr, reporter, nil, "e2e.bnei.dev", fleetSharedOrigin, "main", "test")
	withRepoVault(t, s)
	ctx := context.Background()
	origin := newTestOriginRepo(t)

	if _, err := s.CreateWorkerPod(ctx, &agentfleetv1.CreateWorkerPodRequest{
		SessionId: "task-1", Repo: "dream-analyst", RepoUrl: origin, BaseBranch: "main",
	}); err != nil {
		t.Fatalf("CreateWorkerPod: %v", err)
	}

	// Into THIS SESSION's claude-home, not one directory shared by every pod.
	//
	// The old layout rsync'd --delete over settings.json and skills/ in a
	// single shared directory on every dispatch, while other sessions were
	// mid-turn, with no lock (docs/adr/0048 §4). Per-session seeding removes
	// that race by construction: it is written once, before this pod exists,
	// and nothing rewrites it while the session is live.
	sessionHome := gitMgr.ClaudeHomePath("task-1")
	if b, err := os.ReadFile(filepath.Join(sessionHome, "CLAUDE.md")); err != nil || string(b) != "fleet context" {
		t.Fatalf("expected fleet-shared CLAUDE.md mirrored into this session's claude-home (%s), got %q err %v", sessionHome, b, err)
	}

	// And nothing was written to the shared root that every session used to
	// share — if this file appears, the per-session mount is decorative and
	// two sessions can still overwrite each other's settings.
	if _, err := os.Stat(filepath.Join(claudeHome, "CLAUDE.md")); err == nil {
		t.Error("fleet-shared was seeded into the OLD shared claude-home as well — " +
			"sessions would still be writing over each other")
	}

	// Once the clone exists, a warm does not fetch fleet-shared: a new
	// commit reaches a session only after the background refresh.
	if err := os.WriteFile(filepath.Join(fleetSharedOrigin, "fleet-shared", "CLAUDE.md"), []byte("fleet context, revised"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("commit", "-am", "revise")
	warm := func(id string) string {
		t.Helper()
		if _, err := s.CreateWorkerPod(ctx, &agentfleetv1.CreateWorkerPodRequest{
			SessionId: id, Repo: "dream-analyst", RepoUrl: origin, BaseBranch: "main",
		}); err != nil {
			t.Fatalf("CreateWorkerPod %s: %v", id, err)
		}
		b, _ := os.ReadFile(filepath.Join(gitMgr.ClaudeHomePath(id), "CLAUDE.md"))
		return string(b)
	}
	if got := warm("task-2"); got != "fleet context" {
		t.Errorf("warm with a local clone fetched fleet-shared: got %q", got)
	}
	if err := gitMgr.RefreshFleetShared(ctx, fleetSharedOrigin, "main"); err != nil {
		t.Fatal(err)
	}
	if got := warm("task-3"); got != "fleet context, revised" {
		t.Errorf("after the background refresh: got %q", got)
	}
}

// The worker container runs as uid 1000 and everything the provisioner creates
// is root's, so a claude-home the worker cannot write is a crash loop before
// the session starts: its entrypoint copies plugins in there and dies on
// "Permission denied" under set -e (live, 2026-08-15). fsGroup does not save
// this — the shared PVC is RWX Longhorn, NFS underneath, and gets no kubelet
// ownership pass.
func TestCreateWorkerPod_ClaudeHomeIsWorkerWritable(t *testing.T) {
	s, _, _ := newTestServer(t)
	origin := newTestOriginRepo(t)

	// Pre-created 0755, the way every session dispatched before this fix was:
	// MkdirAll alone would leave it exactly that way.
	home := s.git.ClaudeHomePath("task-1")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatalf("seed claude home: %v", err)
	}

	if _, err := s.CreateWorkerPod(context.Background(), &agentfleetv1.CreateWorkerPodRequest{
		SessionId: "task-1", Repo: "dream-analyst", RepoUrl: origin, BaseBranch: "main",
	}); err != nil {
		t.Fatalf("CreateWorkerPod: %v", err)
	}

	info, err := os.Stat(home)
	if err != nil {
		t.Fatalf("stat claude home: %v", err)
	}
	if info.Mode().Perm() != 0o777 {
		t.Errorf("claude-home must be writable by the worker's uid, got %v", info.Mode().Perm())
	}
}

func TestTearDownSession_Worker_NoopWhenNothingToTearDown(t *testing.T) {
	s, _, _ := newTestServer(t)
	resp, err := s.TearDownSession(context.Background(), &agentfleetv1.TearDownSessionRequest{
		SessionId: "never-existed", Kind: agentfleetv1.SessionKind_SESSION_KIND_WORKER,
	})
	if err != nil {
		t.Fatalf("TearDownSession: %v", err)
	}
	if resp.GetTornDown() {
		t.Errorf("expected torn_down=false for a task with no active worker pod")
	}
}

// TestTearDownSession_Worker_RemovesJobButKeepsWorktree is the regression
// guard reliability-findings.md #2 explicitly notes was missing before
// this fix: teardown deletes the Job, but must leave the worktree/branch
// alone — the old unconditional branch -D here destroyed the only
// reference to a never-pushed branch's commits whenever a terminal status
// was reached via a git push failure.
func TestTearDownSession_Worker_RemovesJobButKeepsWorktree(t *testing.T) {
	s, k8sc, _ := newTestServer(t)
	ctx := context.Background()
	origin := newTestOriginRepo(t)

	if _, err := s.CreateWorkerPod(ctx, &agentfleetv1.CreateWorkerPodRequest{
		SessionId: "task-1", Repo: "dream-analyst", RepoUrl: origin, BaseBranch: "main",
	}); err != nil {
		t.Fatalf("CreateWorkerPod: %v", err)
	}

	resp, err := s.TearDownSession(ctx, &agentfleetv1.TearDownSessionRequest{
		SessionId: "task-1", Kind: agentfleetv1.SessionKind_SESSION_KIND_WORKER,
	})
	if err != nil {
		t.Fatalf("TearDownSession: %v", err)
	}
	if !resp.GetTornDown() {
		t.Errorf("expected torn_down=true")
	}
	if _, exists, err := k8sc.GetWorkerJob(ctx, "task-1"); err != nil || exists {
		t.Fatalf("expected the worker job to be deleted: exists=%v err=%v", exists, err)
	}

	// The session's disk survives teardown — that is what makes a stopped
	// session resumable rather than merely remembered. Only the retention GC
	// reclaims it, and only through SweepSession.
	//
	// This used to check a worktree. There are none now; a session's tree is
	// its own PVC (docs/adr/0048 §4), so this asserts the PVC is still there.
	pvcName := k8s.SessionPVCName("task-1")
	if _, err := k8sc.Core.CoreV1().PersistentVolumeClaims("agent-fleet").Get(ctx, pvcName, metav1.GetOptions{}); err != nil {
		t.Fatalf("expected task-1's working volume to survive teardown, got %v", err)
	}

}

// SweepSession is the one thing that DOES reclaim it, and it must take both
// halves — they live on different volumes, so deleting one and forgetting the
// other leaks silently and forever.
func TestSweepSession_RemovesBothHalvesOfASessionsDisk(t *testing.T) {
	s, k8sc, _ := newTestServer(t)
	ctx := context.Background()
	origin := newTestOriginRepo(t)

	if _, err := s.CreateWorkerPod(ctx, &agentfleetv1.CreateWorkerPodRequest{
		SessionId: "task-1", Repo: "dream-analyst", RepoUrl: origin, BaseBranch: "main",
	}); err != nil {
		t.Fatalf("CreateWorkerPod: %v", err)
	}
	if err := os.MkdirAll(s.git.ClaudeHomePath("task-1"), 0o755); err != nil {
		t.Fatalf("mkdir claude home: %v", err)
	}

	if _, err := s.SweepSession(ctx, &agentfleetv1.SweepSessionRequest{SessionId: "task-1"}); err != nil {
		t.Fatalf("SweepSession: %v", err)
	}

	if _, err := k8sc.Core.CoreV1().PersistentVolumeClaims("agent-fleet").Get(ctx, k8s.SessionPVCName("task-1"), metav1.GetOptions{}); err == nil {
		t.Error("the working volume survived the sweep — the disk it was meant to reclaim is still allocated")
	}
	if _, err := os.Stat(s.git.ClaudeHomePath("task-1")); err == nil {
		t.Error("the SDK state survived the sweep — this is the half that leaks quietly, " +
			"since nothing else ever looks at it again")
	}

	// Sweeping again is a correct no-op: the GC retries a failed sweep on its
	// next pass, and by then one half may already be gone.
	if _, err := s.SweepSession(ctx, &agentfleetv1.SweepSessionRequest{SessionId: "task-1"}); err != nil {
		t.Fatalf("second SweepSession should be a no-op, got %v", err)
	}
}

// commitTo adds one commit to a local git repo — used to move an origin
// forward between syncs so the "how far did it advance" arithmetic has
// something real to measure.
func commitTo(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	gitIn(t, dir, "add", name)
	gitIn(t, dir, "commit", "-m", name)
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@test.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@test.com")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

// SyncRepoCache is the dashboard's manual cache refresh. Its whole value is
// the answer it returns — a human clicking "Sync" is asking whether anything
// moved — so this exercises both branches of EnsureRepoCloned and the
// commit arithmetic, not just the absence of an error.
func TestSyncRepoCache_ReportsCloneThenHowFarItAdvanced(t *testing.T) {
	s, _, _ := newTestServer(t)
	ctx := context.Background()
	origin := newTestOriginRepo(t)

	first, err := s.SyncRepoCache(ctx, &agentfleetv1.SyncRepoCacheRequest{Repo: "dream-analyst", RepoUrl: origin})
	if err != nil {
		t.Fatalf("first SyncRepoCache: %v", err)
	}
	if !first.GetCloned() {
		t.Errorf("first sync of a cold cache should report cloned=true, got %+v", first)
	}
	if first.GetCommitsAdvanced() != 0 {
		t.Errorf("a clone has nothing to have advanced past, got %d", first.GetCommitsAdvanced())
	}
	if first.GetHead() == "" {
		t.Error("expected origin/HEAD to resolve after a clone")
	}

	commitTo(t, origin, "one.txt")
	commitTo(t, origin, "two.txt")

	second, err := s.SyncRepoCache(ctx, &agentfleetv1.SyncRepoCacheRequest{Repo: "dream-analyst", RepoUrl: origin})
	if err != nil {
		t.Fatalf("second SyncRepoCache: %v", err)
	}
	if second.GetCloned() {
		t.Error("second sync found an existing cache and must fetch, not clone")
	}
	if second.GetCommitsAdvanced() != 2 {
		t.Errorf("origin gained 2 commits, reported %d", second.GetCommitsAdvanced())
	}
	if second.GetHead() == first.GetHead() {
		t.Error("expected origin/HEAD to have moved")
	}

	// The case the operator hits most: nothing changed upstream. It must say
	// so rather than repeating the last non-zero count.
	third, err := s.SyncRepoCache(ctx, &agentfleetv1.SyncRepoCacheRequest{Repo: "dream-analyst", RepoUrl: origin})
	if err != nil {
		t.Fatalf("third SyncRepoCache: %v", err)
	}
	if third.GetCommitsAdvanced() != 0 {
		t.Errorf("nothing moved upstream, reported %d", third.GetCommitsAdvanced())
	}
	if third.GetHeadChanged() {
		t.Error("nothing moved upstream, so head_changed must be false")
	}

	// A force-push that rewinds the branch moves origin/HEAD while advancing
	// it by nothing, so the count alone cannot tell it apart from an unchanged
	// cache — and reporting "already current" for it would be a lie about the
	// one thing this button exists to answer.
	gitIn(t, origin, "reset", "--hard", "HEAD~1")
	fourth, err := s.SyncRepoCache(ctx, &agentfleetv1.SyncRepoCacheRequest{Repo: "dream-analyst", RepoUrl: origin})
	if err != nil {
		t.Fatalf("fourth SyncRepoCache: %v", err)
	}
	if fourth.GetCommitsAdvanced() != 0 {
		t.Errorf("a rewind advances nothing, reported %d", fourth.GetCommitsAdvanced())
	}
	if !fourth.GetHeadChanged() {
		t.Error("origin/HEAD was rewound — head_changed must say so")
	}
}

// repo is joined straight into a filesystem path, so an empty one names the
// whole cache directory rather than a repo in it.
func TestSyncRepoCache_RejectsEmptyArguments(t *testing.T) {
	s, _, _ := newTestServer(t)
	for _, tc := range []struct {
		name string
		req  *agentfleetv1.SyncRepoCacheRequest
	}{
		{"no repo", &agentfleetv1.SyncRepoCacheRequest{RepoUrl: "https://example.invalid/x.git"}},
		{"no url", &agentfleetv1.SyncRepoCacheRequest{Repo: "dream-analyst"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.SyncRepoCache(context.Background(), tc.req); status.Code(err) != codes.InvalidArgument {
				t.Errorf("want InvalidArgument, got %v", err)
			}
		})
	}
}

func newDefinitionsOriginRepo(t *testing.T) string {
	t.Helper()
	dir := newTestOriginRepo(t)
	if err := os.MkdirAll(filepath.Join(dir, "definitions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "definitions", "a.yaml"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "."}, {"commit", "-m", "defs"}, {"branch", "defs-branch"}, {"tag", "4.19.0"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@test.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@test.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	return dir
}

func TestListDefinitionFiles(t *testing.T) {
	ctx := context.Background()
	newServer := func(url, version string) *Server {
		return New(newFakeK8sClient(), git.NewManager(t.TempDir()), &fakeEventReporter{}, nil, "e2e.bnei.dev", url, "main", version)
	}
	origin := newDefinitionsOriginRepo(t)

	t.Run("no source", func(t *testing.T) {
		_, err := newServer("", "4.19.0").ListDefinitionFiles(ctx, &agentfleetv1.ListDefinitionFilesRequest{})
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("dev build without an override", func(t *testing.T) {
		_, err := newServer(origin, "dev").ListDefinitionFiles(ctx, &agentfleetv1.ListDefinitionFilesRequest{})
		if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "FLEET_DEFINITIONS_REF") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("release tag by default", func(t *testing.T) {
		resp, err := newServer(origin, "4.19.0").ListDefinitionFiles(ctx, &agentfleetv1.ListDefinitionFilesRequest{})
		paths := map[string]bool{}
		for _, f := range resp.GetFiles() {
			paths[f.GetPath()] = true
		}
		// Plus packs/.listed.md (docs/adr/0063).
		if err != nil || len(paths) != 2 || !paths["definitions/a.yaml"] || !paths["packs/.listed.md"] || resp.GetSha() == "" {
			t.Fatalf("resp %v err %v", resp, err)
		}
	})
	t.Run("override wins over the version", func(t *testing.T) {
		s := newServer(origin, "9.9.9") // no such tag: only the override can succeed
		s.SetDefinitionsRef("defs-branch")
		if _, err := s.ListDefinitionFiles(ctx, &agentfleetv1.ListDefinitionFilesRequest{}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("read failure is Unavailable, never an empty list", func(t *testing.T) {
		_, err := newServer(origin, "9.9.9").ListDefinitionFiles(ctx, &agentfleetv1.ListDefinitionFilesRequest{})
		if status.Code(err) != codes.Unavailable {
			t.Fatalf("got %v", err)
		}
	})
}

// GetVersion tells core which gateway key NAMES exist, never a value.
func TestGetVersion_GatewayKeyNamesOnly(t *testing.T) {
	s, c, _ := newTestServer(t)
	c.GatewayKeys = map[string]string{"DEFINITIONS": "do-not-leak", "CONSOLE": "do-not-leak"}
	resp, err := s.GetVersion(context.Background(), &agentfleetv1.GetVersionRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.GetGatewayKeyNames(); len(got) != 2 || got[0] != "CONSOLE" || got[1] != "DEFINITIONS" {
		t.Fatalf("names = %v", got)
	}
	if strings.Contains(resp.String(), "do-not-leak") {
		t.Fatal("a key value is in the response")
	}
}
