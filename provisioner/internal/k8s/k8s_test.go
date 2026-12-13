package k8s

import (
	"context"
	"reflect"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

func newTestClient() *Client {
	scheme := runtime.NewScheme()
	listKinds := map[schema.GroupVersionResource]string{
		ingressRouteGVR: "IngressRouteList",
	}
	return &Client{
		Core:                  fake.NewSimpleClientset(),
		Dynamic:               dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, listKinds),
		Namespace:             "agent-fleet",
		WorkerImage:           "registry.bnei.lan:5000/agent-fleet-worker:latest",
		SidecarImage:          "registry.bnei.lan:5000/agent-fleet-sidecar:latest",
		WorkspacePVC:          "agent-fleet-workspace",
		PostgresImage:         "postgres:16-alpine",
		RedisImage:            "redis:7-alpine",
		SharedInstancePVCSize: "2Gi",
	}
}

func TestCreateWorkerPod_TwoContainersSharedPVC(t *testing.T) {
	c := newTestClient()
	ctx := context.Background()

	if err := c.CreateWorkerPod(ctx, WorkerPodSpec{SessionID: "task-1", Repo: "dream-analyst", LeaseID: "lease-1", ResumeID: "", ResumeFromSeq: 0, ToolKeys: nil, ServiceRefs: nil, ExtraEnv: nil}); err != nil {
		t.Fatalf("CreateWorkerPod: %v", err)
	}

	job, err := c.Core.BatchV1().Jobs("agent-fleet").Get(ctx, WorkerResourceName("task-1"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if job.Labels[ComponentLabel] != ComponentWorker || job.Labels[RepoLabel] != "dream-analyst" {
		t.Errorf("unexpected labels: %+v", job.Labels)
	}
	// reliability-findings.md #11: core's heartbeat/reclaim stays the sole
	// retry mechanism — a k8s-level retry here would double up against it.
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 0 {
		t.Errorf("expected BackoffLimit 0 (no k8s-level retry), got %v", job.Spec.BackoffLimit)
	}
	if job.Spec.TTLSecondsAfterFinished == nil || *job.Spec.TTLSecondsAfterFinished != workerJobTTLSeconds {
		t.Errorf("expected TTLSecondsAfterFinished %d, got %v", workerJobTTLSeconds, job.Spec.TTLSecondsAfterFinished)
	}
	podSpec := job.Spec.Template.Spec
	if len(podSpec.Containers) != 1 || podSpec.Containers[0].Name != "worker" {
		t.Fatalf("expected 1 container (worker), got %+v", podSpec.Containers)
	}
	// clone THEN sidecar, and the order is load-bearing: a plain init
	// container runs to completion before a native sidecar starts, so the
	// working tree exists before anything reads it. Reversing these would
	// start the sidecar — and therefore unblock the worker — against an empty
	// /workspace (docs/adr/0048 §5).
	if len(podSpec.InitContainers) != 2 {
		t.Fatalf("expected 2 init containers (clone, sidecar), got %+v", podSpec.InitContainers)
	}
	if podSpec.InitContainers[0].Name != "clone" {
		t.Fatalf("clone must run first, got %q", podSpec.InitContainers[0].Name)
	}
	if podSpec.InitContainers[1].Name != "sidecar" {
		t.Fatalf("expected sidecar second, got %q", podSpec.InitContainers[1].Name)
	}
	// The clone container is the only place both volumes are mounted, which is
	// the whole reason the clone happens in the pod rather than in the
	// provisioner.
	clone := podSpec.InitContainers[0]
	var sawTree, sawCache bool
	for _, m := range clone.VolumeMounts {
		if m.MountPath == "/workspace" && m.Name == "session" {
			sawTree = true
		}
		if m.MountPath == "/repo-cache" && m.Name == "shared" && m.ReadOnly {
			sawCache = true
		}
	}
	if !sawTree || !sawCache {
		t.Fatalf("clone container must mount the session volume rw and the repo cache ro, got %+v", clone.VolumeMounts)
	}
	// The wildcard specifically, not a list of paths. safe.directory compares
	// exactly against the path git names, and a local-transport clone names the
	// cache's .git — so listing /repo-cache/<repo> matched nothing and every
	// clone died with "Could not read from remote repository".
	if !strings.Contains(strings.Join(clone.Command, "\n"), "safe.directory '*'") {
		t.Errorf("clone container must wildcard safe.directory, got %q", clone.Command)
	}
	sidecar := podSpec.InitContainers[1]
	if sidecar.RestartPolicy == nil || *sidecar.RestartPolicy != corev1.ContainerRestartPolicyAlways {
		t.Errorf("sidecar init container must be a native sidecar (RestartPolicy: Always), got %v", sidecar.RestartPolicy)
	}
	if sidecar.StartupProbe == nil || sidecar.StartupProbe.HTTPGet == nil || sidecar.StartupProbe.HTTPGet.Path != "/readyz" {
		t.Errorf("sidecar init container must have an HTTP /readyz startup probe so the worker waits for a proven core connection, got %+v", sidecar.StartupProbe)
	}
	// Storage split by access pattern (docs/adr/0048 §4), replacing the single
	// whole-PVC mount every container used to share.
	//
	// The old shape put the working tree, node_modules and the SDK state all
	// on one Longhorn RWX volume measured at 10 MB/s, where a cold
	// `bun install` could not finish in three minutes. The same install takes
	// 2.4 seconds on node-local disk. The four mounts below are that
	// measurement expressed as a pod spec.
	worker := podSpec.Containers[0]
	want := map[string]struct {
		vol      string
		subPath  string
		readOnly bool
	}{
		// Node-local, per session, and the working directory itself.
		"/workspace": {vol: "session", subPath: "tree"},
		// Dependency caches: same node-local volume, so the measured speed
		// applies, and warm across every warm of this session.
		"/cache": {vol: "session", subPath: "cache"},
		// The clone cache every session clones from — read-only, so one
		// session cannot corrupt it for the others.
		"/repo-cache": {vol: "shared", subPath: "repos", readOnly: true},
		// SDK resume state, on replicated storage because losing it loses the
		// ability to continue the conversation at all.
		claudeConfigDir: {vol: "shared", subPath: "claude-home/task-1"},
	}
	got := map[string]corev1.VolumeMount{}
	for _, m := range worker.VolumeMounts {
		got[m.MountPath] = m
	}
	for path, w := range want {
		m, ok := got[path]
		if !ok {
			t.Errorf("worker is missing the %s mount", path)
			continue
		}
		if m.Name != w.vol || m.SubPath != w.subPath || m.ReadOnly != w.readOnly {
			t.Errorf("worker mount %s: got volume=%q subPath=%q readOnly=%v, want volume=%q subPath=%q readOnly=%v",
				path, m.Name, m.SubPath, m.ReadOnly, w.vol, w.subPath, w.readOnly)
		}
	}

	// Every session's cwd is now the same literal path, which is exactly why
	// claude-home has to be per-session: the SDK derives its project state
	// directory from cwd, so without the per-session mount every session would
	// share one `projects/-workspace/` and replay each other's conversations.
	for _, ctr := range []corev1.Container{worker, podSpec.InitContainers[1]} {
		for _, e := range ctr.Env {
			if e.Name == "WORKTREE_PATH" && e.Value != "/workspace" {
				t.Errorf("container %s: WORKTREE_PATH should be the fixed session workdir, got %q", ctr.Name, e.Value)
			}
		}
	}

	if len(podSpec.Volumes) != 4 {
		t.Fatalf("expected four volumes (session, shared, the sidecar's credential Secret, the worker's read token), got: %+v", podSpec.Volumes)
	}
	vols := map[string]string{}
	for _, v := range podSpec.Volumes {
		if v.PersistentVolumeClaim != nil {
			vols[v.Name] = v.PersistentVolumeClaim.ClaimName
		}
	}
	if vols["session"] != SessionPVCName("task-1") {
		t.Errorf("session volume should be this session's own PVC, got %q", vols["session"])
	}
	// Every mount, in every container, must name a volume this pod declares.
	//
	// The fake clientset does not validate this — that check lives in the real
	// API server — so renaming a volume and missing one mount produced a spec
	// that passed every unit test here and was then rejected outright at
	// creation: `initContainers[1].volumeMounts[0].name: Not found:
	// "workspace"`. No Job, no pod, and the only evidence was one provisioner
	// log line. Found in kind; this is the assertion that makes it a test
	// failure instead.
	declared := map[string]bool{}
	for _, v := range podSpec.Volumes {
		declared[v.Name] = true
	}
	all := append(append([]corev1.Container{}, podSpec.Containers...), podSpec.InitContainers...)
	for _, ctr := range all {
		for _, m := range ctr.VolumeMounts {
			if !declared[m.Name] {
				t.Errorf("container %s mounts volume %q, which the pod does not declare — "+
					"the API server rejects the whole Job for this", ctr.Name, m.Name)
			}
		}
	}

	if vols["shared"] != "agent-fleet-workspace" {
		t.Errorf("shared volume should be the fleet-wide PVC, got: %+v", podSpec.Volumes)
	}
}

// findEnv returns the value of the first env var named `name`, and whether
// it was found at all — RESUME_SESSION_ID legitimately has an empty-string
// value for a brand-new task, so "found but empty" and "not set" have to
// be distinguishable.
func findEnv(env []corev1.EnvVar, name string) (string, bool) {
	for _, e := range env {
		if e.Name == name {
			return e.Value, true
		}
	}
	return "", false
}

// TestCreateWorkerPod_ResumeSession covers the sessions redesign's resume
// path (supersedes docs/adr/0021/0025's phase-boundary framing, completes
// the CLAUDE_CONFIG_DIR redirect ADR-0016 described but never wired up) —
// CLAUDE_CONFIG_DIR must always point at the shared PVC (or `resume:` has
// nothing to resume from regardless of what session id is passed), and
// RESUME_SESSION_ID must carry through whatever resumeSessionID was given,
// including empty for a fresh task.
func TestCreateWorkerPod_ResumeSession(t *testing.T) {
	c := newTestClient()
	ctx := context.Background()

	if err := c.CreateWorkerPod(ctx, WorkerPodSpec{SessionID: "task-1", Repo: "dream-analyst", LeaseID: "lease-1", ResumeID: "sess-abc123", ResumeFromSeq: 42, ToolKeys: nil, ServiceRefs: nil, ExtraEnv: nil}); err != nil {
		t.Fatalf("CreateWorkerPod: %v", err)
	}
	job, err := c.Core.BatchV1().Jobs("agent-fleet").Get(ctx, WorkerResourceName("task-1"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	worker := job.Spec.Template.Spec.Containers[0]
	if configDir, ok := findEnv(worker.Env, "CLAUDE_CONFIG_DIR"); !ok || configDir != claudeConfigDir {
		t.Errorf("CLAUDE_CONFIG_DIR = %q (found=%v), want %q", configDir, ok, claudeConfigDir)
	}
	if resumeID, ok := findEnv(worker.Env, "RESUME_SESSION_ID"); !ok || resumeID != "sess-abc123" {
		t.Errorf("RESUME_SESSION_ID = %q (found=%v), want %q", resumeID, ok, "sess-abc123")
	}
	if resumeFromSeq, ok := findEnv(worker.Env, "RESUME_FROM_SEQ"); !ok || resumeFromSeq != "42" {
		t.Errorf("RESUME_FROM_SEQ = %q (found=%v), want %q", resumeFromSeq, ok, "42")
	}
	// Non-empty is the whole contract: the Agent SDK drops tool_progress
	// events entirely unless it thinks it is containerized, which makes the
	// worker's relay for them unreachable. Verified against the SDK bundle's
	// own `if(!process.env.CLAUDE_CODE_REMOTE&&!process.env.CLAUDE_CODE_CONTAINER_ID)break`.
	if containerID, ok := findEnv(worker.Env, "CLAUDE_CODE_CONTAINER_ID"); !ok || containerID == "" {
		t.Errorf("CLAUDE_CODE_CONTAINER_ID = %q (found=%v), want non-empty", containerID, ok)
	}

	// A fresh task (no prior session) must still set RESUME_SESSION_ID —
	// present-but-empty, not omitted, so worker/src/session.ts's env read
	// doesn't have to distinguish "unset" from "empty" itself.
	if err := c.CreateWorkerPod(ctx, WorkerPodSpec{SessionID: "task-2", Repo: "dream-analyst", LeaseID: "lease-2", ResumeID: "", ResumeFromSeq: 0, ToolKeys: nil, ServiceRefs: nil, ExtraEnv: nil}); err != nil {
		t.Fatalf("CreateWorkerPod: %v", err)
	}
	job2, err := c.Core.BatchV1().Jobs("agent-fleet").Get(ctx, WorkerResourceName("task-2"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if resumeID, ok := findEnv(job2.Spec.Template.Spec.Containers[0].Env, "RESUME_SESSION_ID"); !ok || resumeID != "" {
		t.Errorf("fresh task RESUME_SESSION_ID = %q (found=%v), want empty-but-present", resumeID, ok)
	}
	if resumeFromSeq, ok := findEnv(job2.Spec.Template.Spec.Containers[0].Env, "RESUME_FROM_SEQ"); !ok || resumeFromSeq != "0" {
		t.Errorf("fresh task RESUME_FROM_SEQ = %q (found=%v), want %q", resumeFromSeq, ok, "0")
	}
}

func TestGetWorkerJob_ExistsAndVaultLabel(t *testing.T) {
	c := newTestClient()
	ctx := context.Background()

	if err := c.CreateWorkerPod(ctx, WorkerPodSpec{SessionID: "task-1", Repo: "vos-monolith", LeaseID: "lease-1", ResumeID: "", ResumeFromSeq: 0, ToolKeys: nil, ServiceRefs: nil, ExtraEnv: nil}); err != nil {
		t.Fatalf("CreateWorkerPod: %v", err)
	}
	job, exists, err := c.GetWorkerJob(ctx, "task-1")
	if err != nil || !exists {
		t.Fatalf("expected exists=true, got exists=%v err=%v", exists, err)
	}
	if job.TaskID != "task-1" || job.Definition != "" || job.VaultLabel != "" {
		t.Errorf("repo job %+v, want no definition or vault label", job)
	}

	spec := definitionSpec()
	spec.SessionID = "def-1"
	spec.Definition.VaultLabel = "def-1.123"
	if err := c.CreateWorkerPod(ctx, spec); err != nil {
		t.Fatalf("CreateWorkerPod: %v", err)
	}
	if job, _, _ := c.GetWorkerJob(ctx, "def-1"); job.Definition != "dev-dream-analyst" || job.VaultLabel != "def-1.123" {
		t.Errorf("definition job %+v", job)
	}

	_, exists, err = c.GetWorkerJob(ctx, "never-existed")
	if err != nil || exists {
		t.Fatalf("expected exists=false for a missing job, got exists=%v err=%v", exists, err)
	}
}

// This used to also create an e2e pod and assert it was excluded from the
// listing. There are no e2e pods (docs/adr/0048 §6), so what is left to pin is
// that the selector is a selector at all — it must match worker Jobs by label
// rather than returning everything in the namespace, since core reconciles
// every session's pod_phase against this answer and a listing that over- or
// under-reports frees or holds concurrency slots wrongly.
func TestListWorkerJobsByLabel_SelectsWorkerJobs(t *testing.T) {
	c := newTestClient()
	ctx := context.Background()

	if err := c.CreateWorkerPod(ctx, WorkerPodSpec{SessionID: "task-1", Repo: "dream-analyst", LeaseID: "lease-1", ResumeID: "", ResumeFromSeq: 0, ToolKeys: nil, ServiceRefs: nil, ExtraEnv: nil}); err != nil {
		t.Fatalf("CreateWorkerPod: %v", err)
	}

	jobs, err := c.ListWorkerJobsByLabel(ctx)
	if err != nil {
		t.Fatalf("ListWorkerJobsByLabel: %v", err)
	}
	if len(jobs) != 1 || jobs[0].TaskID != "task-1" {
		t.Errorf("expected only the worker job listed, got %+v", jobs)
	}
}

// A Job that is being deleted must not be reported as live.
//
// DeleteWorkerJob uses FOREGROUND propagation deliberately, so the Job object
// survives — finalizer, deletionTimestamp and a Ready count that has not caught
// up — until its Pod is gone. Core reconciles pod_phase against this listing,
// so a dying Job reported as live makes it write RUNNING back over the
// TERMINATED that the very same teardown reported: the row holds a concurrency
// slot it no longer has a pod for, and while it does, WarmIfIdle no-ops on the
// live phase and PostMessage appends the human's message to a session with
// nothing running to read it.
func TestListWorkerJobsByLabel_OmitsAJobThatIsBeingDeleted(t *testing.T) {
	c := newTestClient()
	ctx := context.Background()

	if err := c.CreateWorkerPod(ctx, WorkerPodSpec{SessionID: "task-dying", Repo: "dream-analyst", LeaseID: "lease-1", ResumeID: "", ResumeFromSeq: 0, ToolKeys: nil, ServiceRefs: nil, ExtraEnv: nil}); err != nil {
		t.Fatalf("CreateWorkerPod: %v", err)
	}

	// What foreground propagation leaves behind: still Ready, so jobPhase
	// still says "Running", but on its way out.
	jobs := c.Core.BatchV1().Jobs(c.Namespace)
	job, err := jobs.Get(ctx, WorkerResourceName("task-dying"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	now := metav1.Now()
	job.DeletionTimestamp = &now
	job.Finalizers = []string{"foregroundDeletion"}
	ready := int32(1)
	job.Status.Ready = &ready
	if _, err := jobs.Update(ctx, job, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update job: %v", err)
	}

	live, err := c.ListWorkerJobsByLabel(ctx)
	if err != nil {
		t.Fatalf("ListWorkerJobsByLabel: %v", err)
	}
	if len(live) != 0 {
		t.Errorf("a Job with a deletionTimestamp was reported live: %+v", live)
	}
}

func TestJobPhase_DerivedFromConditions(t *testing.T) {
	ready := func(n int32) *int32 { return &n }
	cases := []struct {
		name  string
		conds []batchv1.JobCondition
		ready *int32
		want  string
	}{
		{"no conditions yet", nil, nil, ""},
		{"complete", []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: "True"}}, nil, "Succeeded"},
		{"failed", []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: "True"}}, nil, "Failed"},
		{"condition present but not True", []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: "False"}}, nil, ""},
		// The string core maps onto POD_PHASE_RUNNING. Without it the upward
		// sync is unreachable and every healthy session sits at SCHEDULED for
		// its whole life — which is what the fleet did until 2026-08-15,
		// while core's test for that sync passed against a fake that returned
		// "Running" the real thing never emitted.
		{"pod ready", nil, ready(1), "Running"},
		// Still pulling/scheduling: Active would be 1 here, which is why the
		// check is on Ready.
		{"pod not ready yet", nil, ready(0), ""},
		// A finished Job whose last pod still reports ready must not read as
		// live — terminal wins.
		{"complete outranks ready", []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: "True"}}, ready(1), "Succeeded"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job := &batchv1.Job{Status: batchv1.JobStatus{Conditions: tc.conds, Ready: tc.ready}}
			if got := jobPhase(job); got != tc.want {
				t.Errorf("jobPhase() = %q, want %q", got, tc.want)
			}
		})
	}
}

// small helper avoiding an extra import for one nested-slice read
// The inverse of the guard this replaces. ADR-0035 injected the executor
// bearer token into every sidecar so ask_thot could register; ADR-0037
// deleted ask_thot but the injection survived the deletion, leaving every
// ordinary repo task holding a cluster credential it cannot use and must
// not have. The token now belongs only to the worker container of a task
// that actually declares cluster-access.
func TestCreateWorkerPod_SidecarCarriesNoClusterCredential(t *testing.T) {
	c := newTestClient()
	c.ThotAuthToken = "test-token"

	if err := c.CreateWorkerPod(context.Background(), WorkerPodSpec{SessionID: "task-1", Repo: "dream-analyst", LeaseID: "lease-1", ResumeID: "", ResumeFromSeq: 0, ToolKeys: nil, ServiceRefs: nil, ExtraEnv: nil}); err != nil {
		t.Fatalf("CreateWorkerPod: %v", err)
	}

	jobs, err := c.Core.BatchV1().Jobs("agent-fleet").List(context.Background(), metav1.ListOptions{})
	if err != nil || len(jobs.Items) != 1 {
		t.Fatalf("expected 1 job, got %d (err=%v)", len(jobs.Items), err)
	}

	// Native sidecar: an init container with restartPolicy Always
	// (needs K8s >= 1.29), not a regular container.
	var sidecar *corev1.Container
	for i, ct := range jobs.Items[0].Spec.Template.Spec.InitContainers {
		if ct.Name == "sidecar" {
			sidecar = &jobs.Items[0].Spec.Template.Spec.InitContainers[i]
		}
	}
	if sidecar == nil {
		t.Fatal("no sidecar container in the worker Job")
	}

	for _, e := range sidecar.Env {
		if strings.HasPrefix(e.Name, "THOT_") || e.Name == "EXECUTOR_ADDR" {
			t.Errorf("sidecar carries %s=%q; cluster credentials belong only to a cluster-access worker container", e.Name, e.Value)
		}
	}
}

// TestCreateWorkerPod_ClusterAccessReachesTheJob proves the cluster-access
// ingredient survives all the way into the real Job spec, not just
// buildIngredients' return value — the wiring between them is where a
// silently-missing capability would hide (docs/adr/0037).
func TestCreateWorkerPod_ClusterAccessReachesTheJob(t *testing.T) {
	c := newTestClient()
	c.ExecutorAddr = "thot-executor.thot.svc.cluster.local:9090"
	c.ThotAuthToken = "tok"

	if err := c.CreateWorkerPod(context.Background(), WorkerPodSpec{SessionID: "task-thot", Repo: "infra-bootstrap", LeaseID: "lease-1", ResumeID: "", ResumeFromSeq: 0, ToolKeys: []string{"cluster-access"}, ServiceRefs: nil, ExtraEnv: nil}); err != nil {
		t.Fatalf("CreateWorkerPod: %v", err)
	}

	jobs, err := c.Core.BatchV1().Jobs("agent-fleet").List(context.Background(), metav1.ListOptions{})
	if err != nil || len(jobs.Items) != 1 {
		t.Fatalf("expected 1 job, got %d (err=%v)", len(jobs.Items), err)
	}
	spec := jobs.Items[0].Spec.Template.Spec

	var staged bool
	for _, ic := range spec.InitContainers {
		if ic.Name == "tool-cluster-access" {
			staged = true
		}
	}
	if !staged {
		t.Error("no tool-cluster-access init container — the kubectl shim is never staged")
	}

	// The worker container is what runs the agent's Bash, so that's where
	// the shim's env has to land.
	var worker *corev1.Container
	for i, ct := range spec.Containers {
		if ct.Name == "worker" {
			worker = &spec.Containers[i]
		}
	}
	if worker == nil {
		t.Fatal("no worker container")
	}
	got := map[string]string{}
	for _, e := range worker.Env {
		got[e.Name] = e.Value
	}
	if got["EXECUTOR_ADDR"] == "" {
		t.Error("EXECUTOR_ADDR missing from the worker container — kubectl shim exits 2")
	}
	// ADR-0086 §6: a path in env, the token in a Secret mounted on the worker only.
	if _, ok := got["THOT_AUTH_TOKEN"]; ok || got["THOT_AUTH_TOKEN_FILE"] != "/run/fleet/cred/thot-token" {
		t.Errorf("worker env THOT_AUTH_TOKEN=%v THOT_AUTH_TOKEN_FILE=%q", got["THOT_AUTH_TOKEN"], got["THOT_AUTH_TOKEN_FILE"])
	}
	var mounted bool
	for _, m := range worker.VolumeMounts {
		mounted = mounted || (m.MountPath == "/run/fleet/cred" && m.SubPath == "" && m.ReadOnly)
	}
	if !mounted {
		t.Error("the worker has no whole-volume credential mount — the shim cannot read its token")
	}
	for _, v := range spec.Volumes {
		if v.Secret != nil && (len(v.Secret.Items) != 1 || v.Secret.Items[0].Key != "thot-token") && v.Name == "cred-worker" {
			t.Errorf("worker volume projects %+v, want only thot-token", v.Secret.Items)
		}
	}
	sec, err := c.Core.CoreV1().Secrets("agent-fleet").Get(context.Background(), CredSecretName("task-thot"), metav1.GetOptions{})
	if err != nil || sec.StringData["thot-token"] != "tok" {
		t.Errorf("credential secret: %v", err)
	}
}

// The browser mount and the env var that points at it are a pair: either
// alone is a silently browser-less session.
//
// This is docs/adr/0044's failure mode with the browsers in a new place. That
// ADR's last of three stacked failures was Playwright looking under
// $HOME/.cache/ms-playwright and reporting the browser as not installed —
// which is exactly what happens if the mount lands and
// PLAYWRIGHT_BROWSERS_PATH does not. The MCP server still starts, the tool
// list still registers, and only a real browser_navigate finds out.
//
// Read-only is asserted too: the cache is 2 GB shared by every session, and a
// writable mount would make one session able to corrupt the browser build all
// the others launch — the shared-writable-volume pattern docs/DECISIONS.md
// forbids.
func TestCreateWorkerPod_MountsTheSharedBrowserCacheReadOnlyAndPointsPlaywrightAtIt(t *testing.T) {
	c := newTestClient()
	ctx := context.Background()

	if err := c.CreateWorkerPod(ctx, WorkerPodSpec{
		SessionID: "task-browsers", Repo: "dream-analyst", LeaseID: "lease-1",
	}); err != nil {
		t.Fatalf("CreateWorkerPod: %v", err)
	}
	job, err := c.Core.BatchV1().Jobs("agent-fleet").Get(ctx, WorkerResourceName("task-browsers"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	worker := job.Spec.Template.Spec.Containers[0]

	var mount *corev1.VolumeMount
	for i, m := range worker.VolumeMounts {
		if m.MountPath == browsersDir {
			mount = &worker.VolumeMounts[i]
		}
	}
	if mount == nil {
		t.Fatalf("worker has no %s mount — every session is browser-less", browsersDir)
	}
	if mount.Name != "shared" || mount.SubPath != browsersSubPath {
		t.Errorf("browser mount = volume %q subPath %q, want shared/%s", mount.Name, mount.SubPath, browsersSubPath)
	}
	if !mount.ReadOnly {
		t.Error("the browser cache is mounted writable — one session can corrupt the browser build every other session launches")
	}

	var browsersPath string
	for _, e := range worker.Env {
		if e.Name == "PLAYWRIGHT_BROWSERS_PATH" {
			browsersPath = e.Value
		}
	}
	if browsersPath != browsersDir {
		t.Errorf("PLAYWRIGHT_BROWSERS_PATH = %q, want %q — without it Playwright looks in $HOME/.cache and reports no browser installed, and the mount above is inert",
			browsersPath, browsersDir)
	}
}

// The cache Job must write the SAME directory the worker pods read, and must
// run the worker image — the playwright/playwright-core versions that decide
// which browser builds are correct live in that image's node_modules, and
// resolving them anywhere else is how the two drift apart (docs/adr/0044).
func TestEnsureBrowserCache_WritesWhatTheWorkersRead(t *testing.T) {
	c := newTestClient()
	ctx := context.Background()

	if err := c.EnsureBrowserCache(ctx); err != nil {
		t.Fatalf("EnsureBrowserCache: %v", err)
	}
	job, err := c.Core.BatchV1().Jobs("agent-fleet").Get(ctx, BrowserCacheJobName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get browser cache job: %v", err)
	}
	ctr := job.Spec.Template.Spec.Containers[0]
	if ctr.Image != c.WorkerImage {
		t.Errorf("cache job image = %q, want the worker image %q", ctr.Image, c.WorkerImage)
	}
	if len(ctr.VolumeMounts) != 1 || ctr.VolumeMounts[0].SubPath != browsersSubPath {
		t.Fatalf("cache job must write the shared PVC's %q subPath, got %+v", browsersSubPath, ctr.VolumeMounts)
	}
	if ctr.VolumeMounts[0].ReadOnly {
		t.Error("the cache job's own mount is read-only — it cannot populate anything")
	}
	// fsGroup, same as worker pods: kubelet chgrps the subPath to gid 1000 and
	// adds g+w, which is what lets this Job write to a root-owned mount root at
	// all. It does NOT make the Job able to chmod that root — see the script
	// assertions below, which is what the first version of this fix got wrong.
	if sc := job.Spec.Template.Spec.SecurityContext; sc == nil || sc.FSGroup == nil || *sc.FSGroup != 1000 {
		t.Error("cache job needs fsGroup 1000, else it cannot write the root-owned subPath")
	}
	script := strings.Join(ctr.Command, "\n")
	// The mount root is owned by root and this Job runs as uid 1000
	// (worker/Dockerfile's `USER bun`), so chmod'ing it is EPERM no matter what
	// fsGroup says — two live KubeJobFailed alerts (2026-08-16, 2026-08-17),
	// both dying on this line after the full download had already succeeded.
	// Only the contents need it; kubelet already gives the root o+rx.
	if strings.Contains(script, "chmod -R o+rX /browsers\n") {
		t.Error("cache job chmods the mount root, which it does not own: EPERM after a 300 MB download")
	}
	if !strings.Contains(script, "chmod -R o+rX /browsers/*") {
		t.Error("cache job never makes the builds world-readable for the workers that mount them")
	}
	// No npm at Job runtime. `bunx @playwright/mcp install-browser` re-resolved
	// the package from the registry, so the cache was filled by whatever build
	// *latest* wanted while every session ran the version worker/Dockerfile
	// pins — docs/adr/0044's mismatch, reintroduced by the installer itself.
	if strings.Contains(script, "bunx") {
		t.Error("cache job resolves its installers from npm at run time, not from the image's pinned ones")
	}
	// BOTH installs, which is the entirety of docs/adr/0044: the two packages
	// bundle different playwright-core versions and resolve different build
	// numbers, so one alone leaves the MCP server unable to launch.
	if !strings.Contains(script, "playwright install chromium") {
		t.Error("cache job never installs chromium")
	}
	if !strings.Contains(script, "install-browser chrome-for-testing") {
		t.Error("cache job skips @playwright/mcp's own browser build — docs/adr/0044: the MCP server " +
			"resolves a different build number and refuses to start on the other one")
	}

	// Re-running against the same image must not churn the Job. It is fired on
	// every provisioner start, and a restart loop that recreates a 2 GB
	// download each time is worse than no cache at all.
	if err := c.EnsureBrowserCache(ctx); err != nil {
		t.Fatalf("second EnsureBrowserCache: %v", err)
	}
	jobs, err := c.Core.BatchV1().Jobs("agent-fleet").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	n := 0
	for _, j := range jobs.Items {
		if j.Name == BrowserCacheJobName {
			n++
		}
	}
	if n != 1 {
		t.Errorf("got %d browser cache jobs after two calls, want 1", n)
	}
}

// TestEnsureBrowserCache_RecreatesAFailedJob guards the other half of the
// 2026-08-17 incident: the crash was one bug, staying crashed was another.
//
// The check used to be image-only and never read .status, so a Job that had
// exhausted its BackoffLimit looked exactly like a healthy completed one.
// Every provisioner start logged "already present for this image" and did
// nothing — the cache stayed dead and the KubeJobFailed alert stayed lit until
// a human ran `kubectl delete job`. A fix that ships without this one still
// needs that human.
func TestEnsureBrowserCache_RecreatesAFailedJob(t *testing.T) {
	c := newTestClient()
	ctx := context.Background()

	if err := c.EnsureBrowserCache(ctx); err != nil {
		t.Fatalf("EnsureBrowserCache: %v", err)
	}
	jobs := c.Core.BatchV1().Jobs("agent-fleet")
	job, err := jobs.Get(ctx, BrowserCacheJobName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	// Same image, but it gave up. This is the shape a BackoffLimitExceeded Job
	// actually has in the cluster.
	job.Status.Conditions = []batchv1.JobCondition{{
		Type:    batchv1.JobFailed,
		Status:  corev1.ConditionTrue,
		Reason:  "BackoffLimitExceeded",
		Message: "Job has reached the specified backoff limit",
	}}
	job.Labels["marker"] = "stale"
	if _, err := jobs.Update(ctx, job, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("seed failed job: %v", err)
	}

	if err := c.EnsureBrowserCache(ctx); err != nil {
		t.Fatalf("EnsureBrowserCache over a failed job: %v", err)
	}
	got, err := jobs.Get(ctx, BrowserCacheJobName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get after recreate: %v", err)
	}
	if got.Labels["marker"] == "stale" {
		t.Error("failed browser cache job was left in place; it will never be retried")
	}

	// A Job that is merely still retrying (under its BackoffLimit, no Failed
	// condition) must be left alone — recreating it restarts the download.
	got.Labels["marker"] = "live"
	if _, err := jobs.Update(ctx, got, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("mark live: %v", err)
	}
	if err := c.EnsureBrowserCache(ctx); err != nil {
		t.Fatalf("third EnsureBrowserCache: %v", err)
	}
	again, err := jobs.Get(ctx, BrowserCacheJobName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get after no-op: %v", err)
	}
	if again.Labels["marker"] != "live" {
		t.Error("a running browser cache job was recreated; that restarts a 300 MB download")
	}
}

// TestCreateWorkerPod_RepoImageAppliesToTheWorkerContainerOnly guards
// `repos.image`, the column docs/adr/0048 §6 put in place of the four
// toolchain ingredients.
//
// The column, its store round-trip and its dashboard input all shipped with
// that ADR — and the value never left core. There was no `image` field on
// CreateWorkerPodRequest, so pod.go took the provisioner's WORKER_IMAGE
// unconditionally and editing the field in the dashboard did nothing at all.
// Nothing errored, because nothing was individually wrong: every layer was
// correct and none of them was connected to the next.
//
// The second half is the other direction of the same bug. The clone init
// container and the sidecar must stay on the fleet's own images: cloning
// needs git, and the sidecar is a fleet binary at a fixed path. A
// repo-supplied image owes neither. Applying the image to all three is a
// one-token mistake (c.WorkerImage -> workerImage on the wrong line) that no
// build or lint would catch, since all four values are plain strings — the
// same shape as the SaveAgentSessionId swap in CLAUDE.md's traps.
func TestCreateWorkerPod_RepoImageAppliesToTheWorkerContainerOnly(t *testing.T) {
	const repoImage = "registry.example.test/some-repo-toolchain:v9"

	for _, tc := range []struct {
		name      string
		specImage string
		wantImage string
	}{
		{name: "repo sets an image", specImage: repoImage, wantImage: repoImage},
		{name: "empty falls back to the fleet default", specImage: "", wantImage: "registry.bnei.lan:5000/agent-fleet-worker:latest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient()
			ctx := context.Background()

			if err := c.CreateWorkerPod(ctx, WorkerPodSpec{
				SessionID: "task-img", Repo: "dream-analyst", LeaseID: "lease-1", Image: tc.specImage,
			}); err != nil {
				t.Fatalf("CreateWorkerPod: %v", err)
			}

			job, err := c.Core.BatchV1().Jobs("agent-fleet").Get(ctx, WorkerResourceName("task-img"), metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get job: %v", err)
			}
			podSpec := job.Spec.Template.Spec

			if got := podSpec.Containers[0].Image; got != tc.wantImage {
				t.Errorf("worker container image = %q, want %q", got, tc.wantImage)
			}

			byName := map[string]string{}
			for _, ic := range podSpec.InitContainers {
				byName[ic.Name] = ic.Image
			}
			if got := byName["clone"]; got != c.WorkerImage {
				t.Errorf("clone init container image = %q, want the fleet's own %q — it needs git, which a repo image need not have", got, c.WorkerImage)
			}
			if got := byName["sidecar"]; got != c.SidecarImage {
				t.Errorf("sidecar image = %q, want %q", got, c.SidecarImage)
			}

			// ResolveImages is what CreateWorkerPodResponse reports back to
			// core, which stores it as "the build this session is running".
			// If it ever disagrees with the pod spec above, the dashboard
			// shows a version no pod is on — and nothing else would notice,
			// because both halves are plausible strings.
			gotWorker, gotSidecar := c.ResolveImages(tc.specImage)
			if gotWorker != podSpec.Containers[0].Image {
				t.Errorf("ResolveImages worker = %q, but the container runs %q", gotWorker, podSpec.Containers[0].Image)
			}
			if gotSidecar != byName["sidecar"] {
				t.Errorf("ResolveImages sidecar = %q, but the container runs %q", gotSidecar, byName["sidecar"])
			}
		})
	}
}

// The worker image pins one exact Agent SDK version, and an env var it stopped
// reading is invisible: nothing errors, nothing logs, and the pod spec still
// reads like a tuned session. That is how USE_API_CLEAR_TOOL_USES,
// API_MAX_INPUT_TOKENS and API_TARGET_INPUT_TOKENS survived the 0.1.77 ->
// 0.3.233 bump as pure decoration — all three are plain strings in 0.1.77's
// cli.js and absent from 0.3.233's native binary.
//
// This is a denylist rather than an exact-set assertion on purpose: adding an
// env var should not need a test edit, but resurrecting one the pinned SDK
// cannot read should fail. ADR-0046 still documents all four as live, so a
// reader following the ADR is the likeliest way one comes back.
//
// It checks the whole worker container, not contextBudgetEnv(), because where
// the var is set is not the point — whether the container gets it is.
func TestCreateWorkerPod_DoesNotSetEnvVarsThePinnedSdkNoLongerReads(t *testing.T) {
	// Verified absent from the pinned SDK's native binary by grepping the
	// binary for each name (see contextBudgetEnv's comment for the method).
	removedFromSdk := map[string]string{
		"USE_API_CLEAR_TOOL_USES": "0.3.233 reads USE_API_CONTEXT_MANAGEMENT instead, and then ANDs it with a literal false",
		"API_MAX_INPUT_TOKENS":    "no successor in 0.3.233",
		"API_TARGET_INPUT_TOKENS": "no successor in 0.3.233",
	}

	c := newTestClient()
	ctx := context.Background()

	if err := c.CreateWorkerPod(ctx, WorkerPodSpec{
		SessionID: "task-env", Repo: "dream-analyst", LeaseID: "lease-1",
	}); err != nil {
		t.Fatalf("CreateWorkerPod: %v", err)
	}

	job, err := c.Core.BatchV1().Jobs("agent-fleet").Get(ctx, WorkerResourceName("task-env"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get job: %v", err)
	}

	for _, env := range job.Spec.Template.Spec.Containers[0].Env {
		if why, dead := removedFromSdk[env.Name]; dead {
			t.Errorf("worker container sets %s=%q, which the pinned Agent SDK does not read (%s) — delete it or replace it with the knob that works", env.Name, env.Value, why)
		}
	}

	// Guards the guard: if the container stopped carrying the surviving knob,
	// the loop above would pass by testing nothing.
	var sawLiveKnob bool
	for _, env := range job.Spec.Template.Spec.Containers[0].Env {
		if env.Name == "MAX_MCP_OUTPUT_TOKENS" {
			sawLiveKnob = true
		}
	}
	if !sawLiveKnob {
		t.Error("worker container has no MAX_MCP_OUTPUT_TOKENS — either contextBudgetEnv stopped being applied, or it is now dead too and this test needs revisiting")
	}
}

// New copies Images onto the Client in newClient: a field added to Images and
// forgotten there compiles, and reaches no pod. Every field is set to a value of
// its own and must arrive under the same name.
func TestNewClientCopiesImages(t *testing.T) {
	var img Images
	iv := reflect.ValueOf(&img).Elem()
	for i := 0; i < iv.NumField(); i++ {
		switch f := iv.Field(i); f.Kind() {
		case reflect.String:
			f.SetString("v-" + iv.Type().Field(i).Name)
		case reflect.Map:
			f.Set(reflect.ValueOf(map[string]string{"k" + iv.Type().Field(i).Name: "v"}))
		case reflect.Struct: // vault.Hosts: strings
			for j := 0; j < f.NumField(); j++ {
				f.Field(j).SetString("v-" + iv.Type().Field(i).Name + "." + f.Type().Field(j).Name)
			}
		default:
			t.Fatalf("Images.%s is a %s: teach this test its shape", iv.Type().Field(i).Name, f.Kind())
		}
	}
	c := newClient(nil, nil, "ns-1", img)
	cv := reflect.ValueOf(c).Elem()
	for i := 0; i < iv.NumField(); i++ {
		name := iv.Type().Field(i).Name
		got := cv.FieldByName(name)
		if !got.IsValid() {
			t.Errorf("Client has no field %s", name)
			continue
		}
		if !reflect.DeepEqual(got.Interface(), iv.Field(i).Interface()) {
			t.Errorf("Client.%s = %v, want %v", name, got.Interface(), iv.Field(i).Interface())
		}
	}
	if c.Namespace != "ns-1" {
		t.Errorf("namespace %q", c.Namespace)
	}
}
