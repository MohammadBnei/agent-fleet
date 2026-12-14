package k8s

import (
	corev1 "k8s.io/api/core/v1"
)

// ReadServiceAccount is the read-only kube identity of every non-definition session pod (ADR-0091 step 11a). Its
// ClusterRole and the pods/log Roles live in infra-bootstrap.
const ReadServiceAccount = "fleet-read"

// WriteServiceAccount is ReadServiceAccount plus edit in namespace fleet-sandbox only (ADR-0091 §3, step 11b); a
// session holding C runs as it. Its RBAC lives in infra-bootstrap.
const WriteServiceAccount = "fleet-agent"

// clusterReadTokenTTL is the projected token's life, a choice (the API floor is 600); the kubelet rotates the file.
const clusterReadTokenTTL = 3600

// applyWorkerRead gives a repo, role or role-character pod (no definition) the read-only identity (the write one
// when write, step 11b), with the token in the WORKER container so plain kubectl works (ADR-0091 step 11a). A
// definition pod gets no kube identity at all (step 11c). Its egress is open, so no CNP label is needed. The namespace item is what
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
