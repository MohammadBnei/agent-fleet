package k8s

import (
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// ReadServiceAccount is the read-only kube identity of a definition with cluster.read (ADR-0084 §6). Its
// ClusterRole and the pods/log Roles live in infra-bootstrap.
const ReadServiceAccount = "fleet-read"

// WriteServiceAccount is ReadServiceAccount plus edit in namespace fleet-sandbox only (ADR-0091 §3, step 11b); a
// session holding C runs as it. Its RBAC lives in infra-bootstrap.
const WriteServiceAccount = "fleet-agent"

// ClusterReadLabel marks a granted pod; infra-bootstrap's CiliumNetworkPolicy admits the API server for it.
// The policy selects the whole pod, so the worker can reach the API port too, without a token: anonymous
// endpoints only, accepted.
const ClusterReadLabel = "fleet.bnei.dev/cluster-read"

// clusterReadTokenTTL is the projected token's life, a choice (the API floor is 600); the kubelet rotates the file.
const clusterReadTokenTTL = 3600

// applyClusterRead also tells the sidecar to serve kubectl_read: FLEET_CLUSTER_READ, the namespaces it may read
// logs in, and the trust set it checks for B (left alone when the memory wiring already set it).
// applyClusterRead names the read ServiceAccount and mounts its token in the sidecar only. The pod keeps
// automountServiceAccountToken false, so the worker never gets one; the projected volume is the only way in.
func applyClusterRead(t *corev1.PodTemplateSpec, logNamespaces []string, trustSet string) {
	ps := &t.Spec
	t.Labels = maps.Clone(t.Labels)
	t.Labels[ClusterReadLabel] = "true"
	ps.ServiceAccountName = ReadServiceAccount
	ps.Volumes = append(ps.Volumes, readTokenVolume(false))
	for i := range ps.InitContainers {
		if c := &ps.InitContainers[i]; c.Name == "sidecar" {
			c.VolumeMounts = append(c.VolumeMounts, readTokenMount())
			c.Env = append(c.Env,
				corev1.EnvVar{Name: "FLEET_CLUSTER_READ", Value: "1"},
				corev1.EnvVar{Name: "FLEET_CLUSTER_LOG_NAMESPACES", Value: strings.Join(logNamespaces, ",")})
			if trustSet != "" && !slices.ContainsFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == "FLEET_TRUST_SET" }) {
				c.Env = append(c.Env, corev1.EnvVar{Name: "FLEET_TRUST_SET", Value: trustSet})
			}
		}
	}
}

// applyWorkerRead gives a repo, role or role-character pod (no definition) the read-only identity (the write one
// when write, step 11b), with
// the token in the WORKER container so plain kubectl works (ADR-0091 step 11a). Its egress is open, so the
// ClusterReadLabel the definition-egress-lock sibling policy needs is not set. The namespace item is what
// kubectl's in-cluster config reads for the default namespace.
func applyWorkerRead(ps *corev1.PodSpec, write bool) {
	ps.ServiceAccountName = ReadServiceAccount
	if write {
		ps.ServiceAccountName = WriteServiceAccount
	}
	ps.Volumes = append(ps.Volumes, readTokenVolume(true))
	for i := range ps.Containers {
		if c := &ps.Containers[i]; c.Name == "worker" {
			c.VolumeMounts = append(c.VolumeMounts, readTokenMount())
		}
	}
}

// readTokenVolume is the only way a token enters a pod: automountServiceAccountToken stays false.
func readTokenVolume(withNamespace bool) corev1.Volume {
	ttl := int64(clusterReadTokenTTL)
	src := []corev1.VolumeProjection{
		{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: &ttl}},
		{ConfigMap: &corev1.ConfigMapProjection{
			LocalObjectReference: corev1.LocalObjectReference{Name: "kube-root-ca.crt"},
			Items:                []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}},
		}},
	}
	if withNamespace {
		src = append(src, corev1.VolumeProjection{DownwardAPI: &corev1.DownwardAPIProjection{Items: []corev1.DownwardAPIVolumeFile{
			{Path: "namespace", FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}}}})
	}
	return corev1.Volume{Name: "kube-read", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: src}}}
}

func readTokenMount() corev1.VolumeMount {
	return corev1.VolumeMount{Name: "kube-read", MountPath: "/var/run/secrets/kubernetes.io/serviceaccount", ReadOnly: true}
}
