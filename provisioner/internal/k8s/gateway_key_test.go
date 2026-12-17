package k8s

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// docs/adr/0088: a role pod gets the shared key, any other repo pod the console key; no key provisioned leaves the
// Secret without GATEWAY_KEY so the sidecar answers 503. The key goes to the Secret only, never the Job.
func TestCreateWorkerPod_GatewayKey(t *testing.T) {
	for _, tc := range []struct {
		name, role, want string
		keys             map[string]string
	}{
		{"role pod takes the shared key", "ops", "gw-shared-key", map[string]string{"CONSOLE": "gw-console-key", "DEFINITIONS": "gw-shared-key"}},
		{"repo pod takes the console key", "", "gw-console-key", map[string]string{"CONSOLE": "gw-console-key", "DEFINITIONS": "gw-shared-key"}},
		{"role pod without a shared key has none", "ops", "", map[string]string{"CONSOLE": "gw-console-key"}},
	} {
		c := newTestClient()
		c.GatewayURL, c.GatewayKeys = "http://gw.test:8080", tc.keys
		ctx := context.Background()
		if err := c.CreateWorkerPod(ctx, WorkerPodSpec{
			SessionID: "task-1", Repo: "r", RepoURL: "https://github.com/o/r.git", LeaseID: "l", Role: tc.role,
			RepoVault: &RepoVault{Vault: "owner-o", ProxyURL: "http://tok@vault:1", DeadlineSeconds: 60, VaultLabel: "task-1.1"},
		}); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		sec, err := c.Core.CoreV1().Secrets("agent-fleet").Get(ctx, CredSecretName("task-1"), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := sec.StringData["GATEWAY_KEY"]; got != tc.want {
			t.Errorf("%s: GATEWAY_KEY %q, want %q", tc.name, got, tc.want)
		}
		job, _ := c.Core.BatchV1().Jobs("agent-fleet").Get(ctx, WorkerResourceName("task-1"), metav1.GetOptions{})
		var sidecarKeyMounted bool
		for _, v := range job.Spec.Template.Spec.Volumes {
			if v.Name == "cred-sidecar" {
				for _, it := range v.Secret.Items {
					sidecarKeyMounted = sidecarKeyMounted || it.Key == "GATEWAY_KEY"
				}
			}
			if v.Name == "cred-worker" {
				t.Errorf("%s: worker has a cred volume", tc.name)
			}
		}
		if sidecarKeyMounted != (tc.want != "") {
			t.Errorf("%s: sidecar mounts the key = %v", tc.name, sidecarKeyMounted)
		}
		// llm_query is defined only when the key file is named (ADR-0090 §3).
		var keyFileEnv bool
		for _, ic := range job.Spec.Template.Spec.InitContainers {
			for _, e := range ic.Env {
				keyFileEnv = keyFileEnv || e.Name == "FLEET_GATEWAY_KEY_FILE"
			}
		}
		if keyFileEnv != (tc.want != "") {
			t.Errorf("%s: FLEET_GATEWAY_KEY_FILE set = %v", tc.name, keyFileEnv)
		}
	}
}

func TestGatewayKeyNames(t *testing.T) {
	c := newTestClient()
	c.GatewayKeys = map[string]string{"MY_DEF": "secret-b", "CONSOLE": "secret-a"}
	got := c.GatewayKeyNames()
	if len(got) != 2 || got[0] != "CONSOLE" || got[1] != "MY_DEF" {
		t.Fatalf("names = %v", got)
	}
}
