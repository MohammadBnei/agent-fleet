package k8s

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// docs/adr/0083 amendment 2026-12-14: only the write vault holds the realm
// token, so only a write repo pod registers the realm MCP server. The read
// twin must not set FLEET_REALM_MCP, and realm.bnei.dev stays off NO_PROXY so
// the sidecar router sends it to the vault.
func TestCreateWorkerPod_RealmMCPFlag(t *testing.T) {
	for _, tc := range []struct {
		name     string
		readOnly bool
		want     bool
	}{{"write", false, true}, {"read", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient()
			ctx := context.Background()
			spec := WorkerPodSpec{
				SessionID: "task-r", Repo: "r", LeaseID: "l",
				RepoVault: &RepoVault{Vault: "owner-o", ProxyURL: "http://tok@vault:1", DeadlineSeconds: 60, VaultLabel: "task-r.1", ReadOnly: tc.readOnly},
			}
			if err := c.CreateWorkerPod(ctx, spec); err != nil {
				t.Fatalf("CreateWorkerPod: %v", err)
			}
			job, err := c.Core.BatchV1().Jobs("agent-fleet").Get(ctx, WorkerResourceName("task-r"), metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			env := container(t, job, "worker").Env
			got, ok := findEnv(env, "FLEET_REALM_MCP")
			if ok != tc.want || (ok && got != "1") {
				t.Errorf("FLEET_REALM_MCP = %q present=%v, want present=%v", got, ok, tc.want)
			}
			if np, _ := findEnv(env, "NO_PROXY"); strings.Contains(np, "realm.bnei.dev") || strings.Contains(np, ".bnei.dev") {
				t.Errorf("NO_PROXY %q must not bypass the vault for realm.bnei.dev", np)
			}
		})
	}
}
