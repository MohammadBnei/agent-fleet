package k8s

import (
	"context"
	"fmt"
	"log/slog"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// sessionWorkdir is where a session's working tree is mounted, and it is the
// same path for every session — which is a change with a consequence worth
// stating (docs/adr/0048 §4).
//
// The Agent SDK derives its per-project state directory from `cwd`, replacing
// every non-alphanumeric character with `-`. Under the old layout each cwd was
// a distinct worktree path, so those directories were naturally disjoint. Now
// every session's cwd is `/workspace`, so every session encodes to the same
// `projects/-workspace/`. The per-session claude-home MOUNT is what keeps them
// apart; without it, resume state from different sessions would land in one
// directory and the SDK would replay the wrong conversation.
const sessionWorkdir = "/workspace"

// sessionPVCSize bounds one session's working tree plus its dependency caches.
//
// 10Gi, down from 20: a working tree with node_modules and a Go build cache is
// single-digit GB, and the two worker nodes have ~85 and ~50 GiB allocatable
// between at most five concurrent sessions plus whatever retention has not yet
// reclaimed.
//
// Under `local-path` this number is ADVISORY — the provisioner hands out a
// hostPath directory and nothing enforces the request, so this does not stop a
// session filling the node. SESSION_RETENTION is what actually bounds the
// disk; this is what a future non-hostPath class would honour, and what makes
// the intent legible in `kubectl get pvc`.
const sessionPVCSize = "10Gi"

// SessionPVCName is the per-session working volume's name. Derived, not
// stored: Kubernetes is the source of truth for whether it exists, and a
// derived name means the GC can delete one without first looking up a row.
func SessionPVCName(sessionID string) string {
	return "session-" + shortID(sessionID)
}

// EnsureSessionPVC creates the session's working volume if it is absent.
//
// Idempotent by AlreadyExists rather than by a get-then-create: two warms of
// the same session can race, and the second one finding the volume already
// there is the normal case, not an error. It is also what makes a resumed
// session reuse its tree instead of re-cloning.
//
// StorageClassName comes from SESSION_STORAGE_CLASS, and an unset value falls
// through to the cluster default rather than to a hardcoded name. That is the
// whole reason it is opt-in: naming a class that does not exist in a given
// cluster leaves every session Pending forever, with no error anyone sees.
//
// On ukubi-cluster it is set to `local-path` (k8s/provisioner/deployment.yaml).
// The default there is `longhorn`, which docs/adr/0048 §4 measured at 10 MB/s
// against 1069 MB/s node-local — so leaving this unset in production is not a
// neutral choice, it is a 107x one.
func (c *Client) EnsureSessionPVC(ctx context.Context, sessionID, repo string) error {
	return c.ensureSessionPVC(ctx, sessionID, repo, c.SessionStorageClass)
}

func (c *Client) ensureSessionPVC(ctx context.Context, sessionID, repo, class string) error {
	name := SessionPVCName(sessionID)
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: c.Namespace,
			Labels:    WorkerLabels(sessionID, repo),
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			// RWO is correct and not a limitation: exactly one pod ever mounts
			// this volume, because a session has at most one pod.
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse(sessionPVCSize),
				},
			},
		},
	}
	if class != "" {
		pvc.Spec.StorageClassName = &class
	}

	_, err := c.Core.CoreV1().PersistentVolumeClaims(c.Namespace).Create(ctx, pvc, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		// A PVC made under another class stays on it (class is immutable): say so.
		if old, gerr := c.Core.CoreV1().PersistentVolumeClaims(c.Namespace).Get(ctx, name, metav1.GetOptions{}); gerr == nil && class != "" &&
			(old.Spec.StorageClassName == nil || *old.Spec.StorageClassName != class) {
			slog.Warn("k8s EnsureSessionPVC: existing pvc has a different storage class", "sessionId", sessionID, "pvc", name, "want", class)
		}
		return nil
	}
	if err != nil {
		slog.Error("k8s EnsureSessionPVC", "sessionId", sessionID, "pvc", name, "error", err)
		return fmt.Errorf("create session pvc: %w", err)
	}
	slog.Info("k8s EnsureSessionPVC", "sessionId", sessionID, "pvc", name)
	return nil
}

// DeleteSessionPVC reclaims a session's working volume. This is half of the
// retention GC; the other half is the SDK state directory on the shared
// volume, removed by the git manager.
//
// Deleting a PVC that does not exist is a correct no-op — the GC retries a
// failed sweep on its next pass, and by then one half may already be gone.
func (c *Client) DeleteSessionPVC(ctx context.Context, sessionID string) error {
	name := SessionPVCName(sessionID)
	err := c.Core.CoreV1().PersistentVolumeClaims(c.Namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		slog.Error("k8s DeleteSessionPVC", "sessionId", sessionID, "pvc", name, "error", err)
		return fmt.Errorf("delete session pvc: %w", err)
	}
	slog.Info("k8s DeleteSessionPVC", "sessionId", sessionID, "pvc", name)
	return nil
}

// cloneInitContainer prepares the session's working tree from the shared clone
// cache, inside the pod, before anything else runs.
//
// `git clone --shared` writes an alternates file pointing back at the cache
// instead of copying objects, so this is near-instant regardless of repo size.
// Its one hazard is handled on the other side: the cache has gc.auto=0, because
// a `git gc` there can prune objects a live session's own commits reference
// (see git.Manager.disableAutoGC).
//
// Re-running on a warm is a no-op — if /workspace already holds a repository,
// the clone is skipped and the existing tree, with whatever uncommitted work is
// in it, is left exactly as it was. Wiping here would destroy work on every
// resume, which is the failure docs/DECISIONS.md records happening twice.
//
// No branch is created. The fleet does not name branches any more; the agent
// runs `git checkout -b` for whatever it decides to call its work.
func cloneInitContainer(image string, spec WorkerPodSpec) corev1.Container {
	base := spec.BaseBranch
	if base == "" {
		base = "main"
	}
	script := `set -eu
# Git's ownership guard (CVE-2022-24765) refuses every command in a repository
# whose directory belongs to another user. The PVC's mount point is created by
# the kubelet as root and this container runs as the image's non-root user, so
# without this the clone SUCCEEDS and the very next command fails with
# "detected dubious ownership" — which is what happened the first time this
# ran in kind. worker/src/index.ts already carries the same line for the same
# reason; both containers need it because they do not share $HOME.
#
# The wildcard, not the two paths this used to list, because safe.directory is
# an exact compare against the path git NAMES — and a local-transport clone
# enters the cache as a bare gitdir, so the path it wants is
# /repo-cache/<repo>/.git, not the directory above it. Listing the parent
# looked right, matched nothing, and every session died on "Could not read from
# remote repository" — the clone's report of a failure that was really the
# ownership guard. The sidecar container next door already wildcards the same
# way (pod.go's GIT_CONFIG_VALUE_0). This container runs as uid 1000 and
# mounts only its own workspace plus the read-only cache; there is nothing else
# here for a wildcard to over-trust.
git config --global --add safe.directory '*'

` + cloneTail(spec, base)

	res := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("128Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("1000m"),
			corev1.ResourceMemory: resource.MustParse("1Gi"),
		},
	}
	if spec.guaranteed() {
		res = guaranteedResources(cloneGuaranteedCPU, cloneGuaranteedMemory)
	}
	return corev1.Container{
		Name:    "clone",
		Image:   image,
		Command: []string{"sh", "-c", script},
		VolumeMounts: []corev1.VolumeMount{
			{Name: "session", MountPath: sessionWorkdir, SubPath: "tree"},
			repoCacheMount(spec),
		},
		Resources: res,
	}
}

// cloneTail is the part of the clone script from its workspace guard on. The
// same for every pod since docs/adr/0075: none holds a credential its clone
// could use, so none contacts the remote.
func cloneTail(spec WorkerPodSpec, base string) string {
	format := `# A finished clone has the marker (the script's last step) or, if it is a
# repo session's tree from before the marker existed, an index (that clone
# checked out in one step). Either way the agent may have worked there: keep
# it. Anything else is a clone killed mid-way (OOM, eviction, a missing base
# branch; no trap would run), which the agent never ran on, since the worker
# starts only after this container succeeds: wipe it and clone again. A
# --no-checkout clone writes no index until the checkout below.
#
# A kept tree still gets current remote-tracking refs: the same local-transport
# fetch as a fresh clone (origin/* only, never the agent's branches), so a
# standing character re-warmed weeks later does not work from a frozen
# origin/<base>. The base branch fast-forwards only when it is checked out,
# clean and not ahead; any other state is the agent's work and stays as is.
if [ -f %[1]s/.git/fleet-clone-done ] || [ -f %[1]s/.git/index ]; then
  echo "workspace already has a repository, refreshing origin/* only"
  cd %[1]s
  git fetch --no-tags /repo-cache/%[2]s '+refs/remotes/origin/*:refs/remotes/origin/*' || echo "refresh failed, keeping the old refs"
  if [ "$(git symbolic-ref --short -q HEAD || true)" = "%[3]s" ] && [ -z "$(git status --porcelain)" ]; then
    git merge --ff-only -q origin/%[3]s || echo "%[3]s has diverged, left as is"
  fi
  exit 0
fi
mkdir -p %[1]s
find %[1]s -mindepth 1 -delete
git clone --shared --no-checkout /repo-cache/%[2]s %[1]s
cd %[1]s
# docs/adr/0064: local transport only. This container holds no credential and
# never contacts the remote: the fetch names the cache's PATH, not "origin", so
# no reordering can turn it into a remote fetch. It copies the cache's
# REMOTE-TRACKING refs, which the provisioner fetched with its own credentials
# (git.Manager.EnsureRepoFetched, never skipped) just before this pod was
# created, over the ones clone --shared made from the cache's local branches
# (frozen at its first clone), so origin/* is current.
git fetch --no-tags /repo-cache/%[2]s '+refs/remotes/origin/*:refs/remotes/origin/*'
# Before the checkout: the index it writes is what keeps this tree, so the
# remote must already be the real one by then.
git remote set-url origin %[4]s
git checkout -B %[3]s origin/%[3]s
touch .git/fleet-clone-done
`
	return fmt.Sprintf(format, sessionWorkdir, spec.Repo, base, spec.RepoURL)
}
