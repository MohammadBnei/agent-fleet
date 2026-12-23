package grpcserver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
	"github.com/MohammadBnei/agent-fleet/provisioner/internal/forgejo"
	"github.com/MohammadBnei/agent-fleet/provisioner/internal/k8s"
	"github.com/MohammadBnei/agent-fleet/provisioner/internal/vault"
	"github.com/MohammadBnei/agent-fleet/provisioner/internal/vault/vaulttest"
)

// withVault points s at a fake Agent Vault holding the agent token and secrets.
func withVault(t *testing.T, s *Server, secrets map[string]string) *vaulttest.Server {
	t.Helper()
	f := vaulttest.New(t)
	dir := t.TempDir()
	secrets["AGENT_VAULT_TOKEN"] = vaulttest.Token
	if _, ok := secrets["UKUBI_REALM_MCP_TOKEN_FLEET"]; !ok {
		secrets["UKUBI_REALM_MCP_TOKEN_FLEET"] = "realm"
	}
	for k, v := range secrets {
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s.vault = vault.New(f.URL, "agent-vault.agent-vault.svc.cluster.local:14322", dir)
	return f
}

func jobCount(t *testing.T, k8sc *k8s.Client) int {
	t.Helper()
	jobs, err := k8sc.Core.BatchV1().Jobs("agent-fleet").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return len(jobs.Items)
}

// Teardown revokes exactly the pod's own token (its label is on the Job)
// BEFORE the Job delete, a repo session's on its owner vault (docs/adr/0075).
func TestTearDownSession_RevokesBeforeDelete(t *testing.T) {
	s, _, _ := newTestServer(t)
	f := withVault(t, s, map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "oauth"})
	ctx := context.Background()
	if _, err := s.CreateWorkerPod(ctx, &agentfleetv1.CreateWorkerPodRequest{SessionId: "repo-1", Repo: "repo-1", RepoUrl: newTestOriginRepo(t), BaseBranch: "main", TrustSet: "BC", Write: &agentfleetv1.WriteGrant{Forge: true, Cluster: true}}); err != nil {
		t.Fatal(err)
	}
	f.AddSession("owner-mohammadbnei", "repo-2.1")
	if _, err := s.TearDownSession(ctx, &agentfleetv1.TearDownSessionRequest{SessionId: "repo-1"}); err != nil {
		t.Fatal(err)
	}
	if v, _ := f.Get("owner-mohammadbnei"); len(v.Sessions) != 1 || v.Sessions[0].Label != "repo-2.1" {
		t.Errorf("owner vault sessions %+v, want only the other pod's", v.Sessions)
	}
}

// failJob marks a session's Job the way a crashed worker leaves it: Failed,
// and kept by reconcile for its TTL.
func failJob(t *testing.T, k8sc *k8s.Client, id string) {
	t.Helper()
	jobs := k8sc.Core.BatchV1().Jobs("agent-fleet")
	job, err := jobs.Get(context.Background(), k8s.WorkerResourceName(id), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	if _, err := jobs.UpdateStatus(context.Background(), job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// A crashed session's Job is kept for its TTL under the session's own Job name. A terminal Job is replaced: its
// token revoked before its delete, then the new pod created. A live Job is still refused.
func TestCreateWorkerPod_RewarmReplacesTerminalJob(t *testing.T) {
	s, k8sc, _ := newTestServer(t)
	f := withVault(t, s, map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "oauth"})
	ctx := context.Background()
	req := repoRequest(t, "repo-1")
	if _, err := s.CreateWorkerPod(ctx, req); err != nil {
		t.Fatal(err)
	}
	old, _, _ := k8sc.GetWorkerJob(ctx, "repo-1")

	// Live: refused, the running pod and its token untouched.
	if _, err := s.CreateWorkerPod(ctx, req); err == nil {
		t.Fatal("a re-warm over a live Job succeeded")
	}
	if v, _ := f.Get("owner-mohammadbnei"); len(v.Sessions) != 1 || v.Sessions[0].Label != old.VaultLabel {
		t.Fatalf("live pod's token not kept alone: %+v", v.Sessions)
	}

	failJob(t, k8sc, "repo-1")
	oldLiveAtDelete := true
	k8sc.Core.(*fake.Clientset).PrependReactor("delete", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		v, _ := f.Get("owner-mohammadbnei")
		oldLiveAtDelete = slices.ContainsFunc(v.Sessions, func(s vaulttest.Session) bool { return s.Label == old.VaultLabel })
		return false, nil, nil
	})
	if _, err := s.CreateWorkerPod(ctx, req); err != nil {
		t.Fatalf("re-warm after a crash: %v", err)
	}
	if oldLiveAtDelete {
		t.Error("the kept Job's token was still live at its delete")
	}
	j, exists, _ := k8sc.GetWorkerJob(ctx, "repo-1")
	if !exists || j.Terminal() || j.VaultLabel == old.VaultLabel || old.VaultOwner != "owner-mohammadbnei" {
		t.Errorf("new Job %+v exists=%v (old %+v), want a fresh live one on the owner vault", j, exists, old)
	}
	if v, _ := f.Get("owner-mohammadbnei"); len(v.Sessions) != 1 || v.Sessions[0].Label != j.VaultLabel {
		t.Errorf("owner vault sessions %+v, want only the re-warm's", v.Sessions)
	}
}

// Core sends an empty vault set: ReconcileVaults empties every vault left over from definitions and keeps the owner
// vaults (reserved prefix).
func TestReconcileVaults_PrunesLeftoverDefinitionVaults(t *testing.T) {
	s, _, _ := newTestServer(t)
	f := withVault(t, s, map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "oauth"})
	ctx := context.Background()
	if _, err := s.vault.Reconcile(ctx, vault.Spec{Name: "old-one", Services: []vault.Service{{Host: "api.anthropic.com", Secret: "CLAUDE_CODE_OAUTH_TOKEN"}}}); err != nil {
		t.Fatal(err)
	}
	if v, _ := f.Get("old-one"); len(v.Creds) == 0 {
		t.Fatalf("fixture: old-one holds no credential: %+v", v)
	}
	resp, err := s.ReconcileVaults(ctx, &agentfleetv1.ReconcileVaultsRequest{})
	if err != nil || resp.GetPruneError() != "" {
		t.Fatalf("err %v, prune error %q", err, resp.GetPruneError())
	}
	if v, _ := f.Get("old-one"); len(v.Creds) != 0 || string(v.Services) != "[]" {
		t.Errorf("a leftover vault was not emptied: %+v", v)
	}
}

func repoRequest(t *testing.T, id string) *agentfleetv1.CreateWorkerPodRequest {
	return &agentfleetv1.CreateWorkerPodRequest{SessionId: id, Repo: id, RepoUrl: newTestOriginRepo(t), BaseBranch: "main", TrustSet: "BC", Write: &agentfleetv1.WriteGrant{Forge: true, Cluster: true}}
}

func workerEnv(t *testing.T, k8sc *k8s.Client, id string) map[string]string {
	t.Helper()
	job, err := k8sc.Core.BatchV1().Jobs("agent-fleet").Get(context.Background(), k8s.WorkerResourceName(id), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"label:" + k8s.VaultOwnerLabel: job.Spec.Template.Labels[k8s.VaultOwnerLabel]}
	for _, e := range job.Spec.Template.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	if d := job.Spec.ActiveDeadlineSeconds; d != nil {
		env["deadline"] = strconv.FormatInt(*d, 10)
	}
	return env
}

// docs/adr/0075 §7: a repo warm reconciles its owner's vault (passthrough,
// the owner token) and mints the pod's token on it; the pod holds only
// placeholders, the commit identity from config and the 12h cap.
func TestCreateWorkerPod_RepoSessionUsesItsOwnerVault(t *testing.T) {
	t.Setenv("GH_TOKEN", "ghp-bot-sentinel")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "oauth-env-sentinel")
	s, k8sc, _ := newTestServer(t)
	f := withRepoVault(t, s)
	resp, err := s.CreateWorkerPod(context.Background(), repoRequest(t, "repo-1"))
	if err != nil {
		t.Fatal(err)
	}
	if !resp.GetVaultTokenApplied() {
		t.Errorf("response %v", resp)
	}
	v, ok := f.Get("owner-mohammadbnei")
	if !ok || v.Policy != "passthrough" || v.Creds["GH_OWNER_MOHAMMADBNEI"] != "ghs-owner" || len(v.Sessions) != 1 || v.Sessions[0].TTL != 43260 {
		t.Fatalf("owner vault %+v", v)
	}
	env := workerEnv(t, k8sc, "repo-1")
	// The worker proxies through the sidecar's egress router; only the
	// sidecar holds the token.
	if env["HTTPS_PROXY"] != "http://127.0.0.1:9093" {
		t.Errorf("HTTPS_PROXY %q", env["HTTPS_PROXY"])
	}
	for k, val := range env {
		if strings.Contains(val, v.Sessions[0].Token) {
			t.Errorf("worker env %s holds the vault token", k)
		}
	}
	job, _ := k8sc.Core.BatchV1().Jobs("agent-fleet").Get(context.Background(), k8s.WorkerResourceName("repo-1"), metav1.GetOptions{})
	sidecar := map[string]string{}
	for _, c := range job.Spec.Template.Spec.InitContainers {
		if c.Name == "sidecar" {
			for _, e := range c.Env {
				sidecar[e.Name] = e.Value
			}
		}
	}
	sec, err := k8sc.Core.CoreV1().Secrets("agent-fleet").Get(context.Background(), k8s.CredSecretName("repo-1"), metav1.GetOptions{})
	if err != nil || sec.StringData["vault-proxy"] != "http://"+v.Sessions[0].Token+":owner-mohammadbnei@agent-vault.agent-vault.svc.cluster.local:14322" {
		t.Errorf("secret %+v, %v", sec, err)
	}
	if sidecar["FLEET_VAULT_PROXY_FILE"] != "/run/fleet/cred/vault-proxy" || sidecar["FLEET_VAULT_PROXY"] != "" ||
		sidecar["FLEET_VAULT_HOSTS"] != "api.anthropic.com,github.com,api.github.com,realm.bnei.dev" || sidecar["EGRESS_PORT"] != "9093" {
		t.Errorf("sidecar env %v", sidecar)
	}
	for k, want := range map[string]string{
		"GH_TOKEN": k8s.VaultPlaceholder, "CLAUDE_CODE_OAUTH_TOKEN": k8s.VaultPlaceholder,
		"GIT_AUTHOR_EMAIL": "ukubi@bnei.dev", "SSL_CERT_FILE": "/etc/agent-vault/bundle.pem",
		"deadline": "43200", "label:" + k8s.VaultOwnerLabel: "owner-mohammadbnei",
	} {
		if env[k] != want {
			t.Errorf("%s = %q, want %q", k, env[k], want)
		}
	}
	if _, ok := env["LEASE_ID"]; ok {
		t.Error("LEASE_ID reached the worker container")
	}
	if _, ok := env["FLEET_DEFINITION"]; ok {
		t.Error("a repo pod got FLEET_DEFINITION")
	}
	cm, err := k8sc.Core.CoreV1().ConfigMaps("agent-fleet").Get(context.Background(), k8s.VaultCAConfigMap, metav1.GetOptions{})
	if err != nil || !strings.HasSuffix(cm.Data["bundle.pem"], vaulttest.CA) || len(cm.Data["bundle.pem"]) <= len(vaulttest.CA)+1 {
		t.Errorf("CA bundle: %v", err)
	}
}

// No fallback without a mounted file (docs/adr/0075 §10): an owner token that
// cannot be minted refuses the warm before any vault write or Job.
func TestCreateWorkerPod_RepoOwnerMintFailureRefusesTheWarm(t *testing.T) {
	s, k8sc, _ := newTestServer(t)
	f := withRepoVault(t, s)
	s.SetForge(&fakeApp{err: errors.New("github down")}, "github.com")
	_, err := s.CreateWorkerPod(context.Background(), repoRequest(t, "repo-1"))
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("err %v", err)
	}
	if w := f.Writes(); len(w) != 0 {
		t.Errorf("vault writes %v", w)
	}
	if n := jobCount(t, k8sc); n != 0 {
		t.Errorf("%d Jobs", n)
	}
}

// docs/adr/0080 §1: an owner token the App cannot mint falls back to the
// vault's mounted GH_OWNER_<OWNER> file, as a definition vault does. The
// offline local stack provides one; without it the warm is refused
// (TestCreateWorkerPod_RepoOwnerMintFailureRefusesTheWarm).
func TestCreateWorkerPod_OwnerTokenFromTheMountedFile(t *testing.T) {
	s, _, _ := newTestServer(t)
	f := withVault(t, s, map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "oauth", "GH_OWNER_MOHAMMADBNEI": "local-owner-token"})
	s.SetForge(&fakeApp{err: errors.New("github app not mounted")}, "github.com")
	s.SetGitIdentity("ukubi", "ukubi@bnei.dev")
	if _, err := s.CreateWorkerPod(context.Background(), repoRequest(t, "repo-1")); err != nil {
		t.Fatal(err)
	}
	if v, ok := f.Get("owner-mohammadbnei"); !ok || v.Creds["GH_OWNER_MOHAMMADBNEI"] != "local-owner-token" {
		t.Fatalf("owner vault %+v", v)
	}
}

// RefreshVaults pushes a re-minted owner token with no core call at all.
func TestRefreshVaults_PushesOwnerTokens(t *testing.T) {
	s, _, _ := newTestServer(t)
	f := withRepoVault(t, s)
	app := &fakeApp{token: "ghs-1"}
	s.SetForge(app, "github.com")
	s.RefreshVaults(context.Background())
	app.token = "ghs-2"
	s.RefreshVaults(context.Background())
	if v, _ := f.Get("owner-mohammadbnei"); v.Creds["GH_OWNER_MOHAMMADBNEI"] != "ghs-2" {
		t.Errorf("owner vault creds %v", v.Creds)
	}
}

func TestRepoOwner(t *testing.T) {
	for url, want := range map[string]string{
		"https://github.com/MohammadBnei/agent-fleet.git": "MohammadBnei",
		"https://github.com/opus-tech-hq/workspace":       "opus-tech-hq",
		"https://github.com/o/r/":                         "o",
		"/tmp/x/MohammadBnei/origin":                      "MohammadBnei",
		"repo":                                            "",
		"https://github.com/a_b/r.git":                    "",
		"https://evil.example/MohammadBnei/r":             "",
		"http://github.com/MohammadBnei/r":                "",
	} {
		got, err := repoOwner(url, "github.com")
		if got != want || (want == "") != (err != nil) {
			t.Errorf("repoOwner(%q) = %q, %v; want %q", url, got, err, want)
		}
	}
}

// docs/adr/0091 §4: the forge vault and the ServiceAccount follow core's grant, each its own half, and never the set or
// the role: without a grant (an older core) a pod reads, whatever they say.
func TestCreateWorkerPod_WritesWhatCoreGrants(t *testing.T) {
	for _, tc := range []struct {
		name, role, vault string
		write             *agentfleetv1.WriteGrant
	}{
		{"both", "dev", "owner-mohammadbnei", &agentfleetv1.WriteGrant{Forge: true, Cluster: true}},
		{"cluster only", "mender", "ownerread-mohammadbnei", &agentfleetv1.WriteGrant{Cluster: true}},
		{"neither", "reviewer", "ownerread-mohammadbnei", &agentfleetv1.WriteGrant{}},
		{"no grant", "dev", "ownerread-mohammadbnei", nil},
		{"no grant, unknown role", "wizard", "ownerread-mohammadbnei", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, k8sc, _ := newTestServer(t)
			f := withRepoVault(t, s)
			// The real Forgejo client over mounted token files: the read vault must carry the read-scoped
			// token (read:repository), so the wall is the token's scope, not only the marker.
			dir := t.TempDir()
			for k, v := range map[string]string{forgejo.ReadTokenKey: "fj-read", forgejo.WriteTokenKey: "fj-write"} {
				if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			s.SetForge(forgejo.New("https://git.example", dir, []string{"mohammadbnei"}), "github.com")
			req := repoRequest(t, "repo-1")
			req.TrustSet, req.Role, req.Write = "BC", tc.role, tc.write
			if _, err := s.CreateWorkerPod(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			// ADR-0091 step 11b: the ServiceAccount is the grant's other half.
			job, err := k8sc.Core.BatchV1().Jobs("agent-fleet").Get(context.Background(), k8s.WorkerResourceName("repo-1"), metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			wantSA := k8s.WriteServiceAccount
			if !tc.write.GetCluster() {
				wantSA = k8s.ReadServiceAccount
			}
			if got := job.Spec.Template.Spec.ServiceAccountName; got != wantSA {
				t.Errorf("serviceAccountName %q, want %q", got, wantSA)
			}
			v, ok := f.Get(tc.vault)
			if !ok {
				t.Fatalf("no vault %s", tc.vault)
			}
			want := "fj-write"
			if !tc.write.GetForge() {
				want = "fj-read"
			}
			if got := v.Creds["GH_"+strings.ToUpper(strings.ReplaceAll(tc.vault, "-", "_"))]; got != want {
				t.Errorf("forge key %q, want %q", got, want)
			}
			if _, has := v.Creds["FLEET_VAULT_READ_ONLY"]; has != !tc.write.GetForge() {
				t.Errorf("read-only marker %v, want %v", has, !tc.write.GetForge())
			}
			if len(v.Sessions) != 1 {
				t.Errorf("token minted on %s: %d sessions", tc.vault, len(v.Sessions))
			}
		})
	}
}

// docs/adr/0091 §5: a role pod runs the definition hardening (FLEET_DEFINITION=role:<role>), holds the shared
// definitions gateway key, ; a repo pod with no role is as before.
func TestCreateWorkerPod_RolePod(t *testing.T) {
	s, k8sc, _ := newTestServer(t)
	withRepoVault(t, s)
	k8sc.GatewayURL, k8sc.GatewayKeys = "http://gw.test:8080", map[string]string{"CONSOLE": "console", "DEFINITIONS": "shared"}
	for id, tc := range map[string]struct{ role, def, key string }{
		"plain-1": {"", "", "console"},
		"role-1":  {"dev", "role:dev", "shared"},
	} {
		req := repoRequest(t, id)
		req.Role = tc.role
		if _, err := s.CreateWorkerPod(context.Background(), req); err != nil {
			t.Fatal(err)
		}
		if got := workerEnv(t, k8sc, id)["FLEET_DEFINITION"]; got != tc.def {
			t.Errorf("%s: FLEET_DEFINITION %q, want %q", id, got, tc.def)
		}
		sec, err := k8sc.Core.CoreV1().Secrets("agent-fleet").Get(context.Background(), k8s.CredSecretName(id), metav1.GetOptions{})
		if err != nil || sec.StringData["GATEWAY_KEY"] != tc.key {
			t.Errorf("%s: GATEWAY_KEY %q (%v), want %q", id, sec.StringData["GATEWAY_KEY"], err, tc.key)
		}
	}
}
