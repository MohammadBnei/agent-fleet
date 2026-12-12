package k8s

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// docs/adr/0086 §6: no credential in any pod's env. The per-warm lease, vault
// session token and executor token live in one per-pod Secret, mounted as
// files (no subPath, so kubelet refreshes them), and env holds the paths.
const (
	credDir = "/run/fleet/cred"

	credKeyLease      = "lease"
	credKeyVaultProxy = "vault-proxy"
	credKeyThot       = "thot-token"
	credKeyGateway    = "GATEWAY_KEY"

	// Path env the sidecar and the kubectl shim read (the value is a path).
	LeaseIDFileEnv       = "LEASE_ID_FILE"
	VaultProxyFileEnv    = "FLEET_VAULT_PROXY_FILE"
	ThotAuthTokenFileEnv = "THOT_AUTH_TOKEN_FILE"
)

// CredSecretName is a session's credential Secret.
func CredSecretName(taskID string) string { return WorkerResourceName(taskID) + "-cred" }

// credVolume projects the named keys of the pod's Secret. One volume per
// container, so the worker never sees the lease or the vault token and the
// sidecar never sees the executor token.
func credVolume(name, secret string, keys ...string) (corev1.Volume, corev1.VolumeMount) {
	items := make([]corev1.KeyToPath, len(keys))
	for i, k := range keys {
		items[i] = corev1.KeyToPath{Key: k, Path: k}
	}
	mode := int32(0o440) // group-readable: fsGroup 1000 is the containers' group
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: secret, Items: items, DefaultMode: &mode,
		}}},
		corev1.VolumeMount{Name: name, MountPath: credDir, ReadOnly: true}
}

// createCredSecret writes the pod's Secret before its Job. A leftover from a
// previous warm (its Job's delete may not have collected it yet) is deleted and
// created again, so it has a new UID and the old Job's collection cannot take
// it. A Secret whose Job still exists belongs to a live pod: it is an error and
// is left alone.
func (c *Client) createCredSecret(ctx context.Context, taskID string, data map[string]string) error {
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: CredSecretName(taskID), Namespace: c.Namespace, Labels: map[string]string{TaskIDLabel: taskID}},
		Type:       corev1.SecretTypeOpaque,
		StringData: data,
	}
	secrets := c.Core.CoreV1().Secrets(c.Namespace)
	_, err := secrets.Create(ctx, s, metav1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	old, err := secrets.Get(ctx, s.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	jobs := c.Core.BatchV1().Jobs(c.Namespace)
	names := []string{WorkerResourceName(taskID)}
	for _, o := range old.OwnerReferences {
		if o.Kind == "Job" {
			names = append(names, o.Name)
		}
	}
	for _, n := range names {
		if _, err := jobs.Get(ctx, n, metav1.GetOptions{}); err == nil {
			return fmt.Errorf("credential secret %s belongs to live job %s: %w", s.Name, n, errCredSecretLive)
		} else if !apierrors.IsNotFound(err) {
			return err
		}
	}
	// UID precondition: never delete a Secret a concurrent warm just replaced.
	if err := ignoreNotFound(secrets.Delete(ctx, s.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &old.UID}})); err != nil {
		return err
	}
	_, err = secrets.Create(ctx, s, metav1.CreateOptions{})
	return err
}

var errCredSecretLive = errors.New("a live pod owns it")

// adoptCredSecret makes the Job the Secret's owner, so the Job's deletion
// (teardown, TTL, reconcile) collects it.
func (c *Client) adoptCredSecret(ctx context.Context, taskID string, job *batchv1.Job) error {
	ref := fmt.Sprintf(`{"metadata":{"ownerReferences":[{"apiVersion":"batch/v1","kind":"Job","name":%q,"uid":%q}]}}`, job.Name, job.UID)
	_, err := c.Core.CoreV1().Secrets(c.Namespace).Patch(ctx, CredSecretName(taskID), types.MergePatchType, []byte(ref), metav1.PatchOptions{})
	return err
}

// DeleteCredSecret is best effort: the owner reference is the real cleanup.
// It runs under its own short budget, so a cancelled request still cleans up.
func (c *Client) DeleteCredSecret(ctx context.Context, taskID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := ignoreNotFound(c.Core.CoreV1().Secrets(c.Namespace).Delete(ctx, CredSecretName(taskID), metav1.DeleteOptions{})); err != nil {
		slog.Warn("k8s DeleteCredSecret", "sessionId", taskID, "error", err)
	}
}

// SharedDefinitionsKey is the suffix of the key shared by definitions that have none of their own.
const SharedDefinitionsKey = "DEFINITIONS"

// gatewayKey is the llm-gateway key for this pod (docs/adr/0088): a definition's
// own, else (only when core said the session's model is a gateway id, so a pod
// that never uses the gateway never holds a budget) the shared definitions key;
// a repo session's shared console key; "" when none was provisioned. A
// definition never gets the console key.
func (c *Client) gatewayKey(spec WorkerPodSpec) string {
	if spec.Definition == nil {
		if spec.Role != "" { // docs/adr/0091 §5: a role pod is never on the owner's console key
			return c.GatewayKeys[SharedDefinitionsKey]
		}
		return c.GatewayKeys["CONSOLE"]
	}
	if k := c.GatewayKeys[strings.ToUpper(strings.ReplaceAll(spec.Definition.Name, "-", "_"))]; k != "" {
		return k
	}
	if spec.SharedGatewayKey {
		return c.GatewayKeys[SharedDefinitionsKey]
	}
	return ""
}

// GatewayKeyNames is the suffixes of the keys this process holds, sorted. Never the values.
func (c *Client) GatewayKeyNames() []string {
	names := make([]string, 0, len(c.GatewayKeys))
	for k := range c.GatewayKeys {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}
