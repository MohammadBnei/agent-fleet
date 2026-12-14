package k8s

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func hasMount(c corev1.Container, name string) bool {
	for _, m := range c.VolumeMounts {
		if m.Name == name {
			return true
		}
	}
	return false
}

// ADR-0091 step 11a: a pod with no definition runs as fleet-read with the token in the worker only.
func TestWorkerReadServiceAccount(t *testing.T) {
	c := newTestClient()
	ctx := context.Background()
	if err := c.CreateWorkerPod(ctx, WorkerPodSpec{SessionID: "t3", Repo: "r", LeaseID: "l"}); err != nil {
		t.Fatal(err)
	}
	job, err := c.Core.BatchV1().Jobs("agent-fleet").Get(ctx, WorkerResourceName("t3"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ps := job.Spec.Template.Spec
	if ps.ServiceAccountName != ReadServiceAccount {
		t.Errorf("serviceAccountName = %q, want %q", ps.ServiceAccountName, ReadServiceAccount)
	}
	if ps.AutomountServiceAccountToken == nil || *ps.AutomountServiceAccountToken {
		t.Error("automount must stay off")
	}
	for _, ic := range ps.InitContainers {
		if hasMount(ic, "kube-read") {
			t.Errorf("%s mounts the read token", ic.Name)
		}
	}
	var worker bool
	for _, c := range ps.Containers {
		if c.Name != "worker" {
			if hasMount(c, "kube-read") {
				t.Errorf("%s mounts the read token", c.Name)
			}
			continue
		}
		for _, m := range c.VolumeMounts {
			if m.Name == "kube-read" {
				worker = true
				if m.MountPath != "/var/run/secrets/kubernetes.io/serviceaccount" || !m.ReadOnly {
					t.Errorf("worker kube-read mount = %q readOnly %v", m.MountPath, m.ReadOnly)
				}
			}
		}
	}
	if !worker {
		t.Error("worker lacks the read token")
	}
	for _, v := range ps.Volumes {
		if v.Name == "kube-read" {
			src := v.Projected.Sources
			if len(src) != 3 || src[0].ServiceAccountToken == nil || src[1].ConfigMap == nil ||
				src[2].DownwardAPI == nil || src[2].DownwardAPI.Items[0].Path != "namespace" {
				t.Errorf("kube-read projection = %+v", src)
			}
		}
	}
}

// ADR-0091 step 11b: ClusterWrite swaps the ServiceAccount to fleet-agent; the token mount is unchanged.
func TestWorkerWriteServiceAccount(t *testing.T) {
	c := newTestClient()
	ctx := context.Background()
	if err := c.CreateWorkerPod(ctx, WorkerPodSpec{SessionID: "t4", Repo: "r", LeaseID: "l", ClusterWrite: true}); err != nil {
		t.Fatal(err)
	}
	job, err := c.Core.BatchV1().Jobs("agent-fleet").Get(ctx, WorkerResourceName("t4"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := job.Spec.Template.Spec.ServiceAccountName; got != WriteServiceAccount {
		t.Errorf("serviceAccountName = %q, want %q", got, WriteServiceAccount)
	}
}

// A definition pod never takes the write identity, whatever ClusterWrite says.
func TestDefinitionPodIgnoresClusterWrite(t *testing.T) {
	c := newTestClient()
	ctx := context.Background()
	if err := c.CreateWorkerPod(ctx, WorkerPodSpec{SessionID: "t5", Repo: "r", LeaseID: "l", ClusterWrite: true,
		Definition: &DefinitionProfile{Name: "d", ProxyURL: "http://p", DeadlineSeconds: 60}}); err != nil {
		t.Fatal(err)
	}
	job, _ := c.Core.BatchV1().Jobs("agent-fleet").Get(ctx, WorkerResourceName("t5"), metav1.GetOptions{})
	if got := job.Spec.Template.Spec.ServiceAccountName; got != "" {
		t.Errorf("definition pod serviceAccountName = %q", got)
	}
}
