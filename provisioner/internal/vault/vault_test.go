package vault_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MohammadBnei/agent-fleet/provisioner/internal/vault"
	"github.com/MohammadBnei/agent-fleet/provisioner/internal/vault/vaulttest"
)

// setup returns a client on a fake vault with the agent token and the given
// secret files in its secrets dir.
func setup(t *testing.T, secrets map[string]string) (*vault.Client, *vaulttest.Server, string) {
	t.Helper()
	f := vaulttest.New(t)
	dir := t.TempDir()
	writeSecrets(t, dir, map[string]string{"AGENT_VAULT_TOKEN": vaulttest.Token})
	writeSecrets(t, dir, secrets)
	return vault.New(f.URL, "agent-vault.agent-vault.svc.cluster.local:14322", dir), f, dir
}

func writeSecrets(t *testing.T, dir string, m map[string]string) {
	t.Helper()
	for k, v := range m {
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func notesSpec() vault.Spec {
	return vault.Spec{Name: "dev-notes", Services: []vault.Service{
		{Host: "github.com", Paths: []string{"/MohammadBnei/notes/*", "/MohammadBnei/notes.git/*"}, Secret: "GH_DEV_NOTES"},
		{Host: "api.github.com", Paths: []string{"/repos/MohammadBnei/notes/*"}, Secret: "GH_DEV_NOTES"},
		{Host: "api.anthropic.com", Secret: "CLAUDE_CODE_OAUTH_TOKEN"},
	}}
}

var notesSecrets = map[string]string{"GH_DEV_NOTES": "ghp-sentinel-value", "CLAUDE_CODE_OAUTH_TOKEN": "oauth-sentinel-value", "UKUBI_REALM_MCP_TOKEN_FLEET": "realm-sentinel-value"}

type svc struct {
	Name string `json:"name"`
	Host string `json:"host"`
	Auth struct {
		Type     string `json:"type"`
		Token    string `json:"token,omitempty"`
		Username string `json:"username,omitempty"`
		Password string `json:"password,omitempty"`
	} `json:"auth"`
}

func services(t *testing.T, f *vaulttest.Server, name string) []svc {
	t.Helper()
	v, ok := f.Get(name)
	if !ok {
		t.Fatalf("no vault %s", name)
	}
	var out []svc
	if err := json.Unmarshal(v.Services, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestReconcile_CreatesVaultServicesPolicyCredentials(t *testing.T) {
	c, f, _ := setup(t, notesSecrets)
	if _, err := c.Reconcile(context.Background(), notesSpec()); err != nil {
		t.Fatal(err)
	}
	v, _ := f.Get("dev-notes")
	if v.Policy != "deny" {
		t.Errorf("policy %q", v.Policy)
	}
	want := map[string]string{"GH_DEV_NOTES": "ghp-sentinel-value", "CLAUDE_CODE_OAUTH_TOKEN": "oauth-sentinel-value", "FLEET_VAULT_GIT_USERNAME": "x-access-token"}
	if len(v.Creds) != len(want) {
		t.Errorf("%d creds, want %d", len(v.Creds), len(want))
	}
	for k, x := range want {
		if v.Creds[k] != x {
			t.Errorf("cred %s not set to its file's value", k)
		}
	}
	got := map[string]svc{}
	for _, s := range services(t, f, "dev-notes") {
		got[s.Host] = s
	}
	for host, want := range map[string]string{
		"api.anthropic.com:443":                         "bearer/CLAUDE_CODE_OAUTH_TOKEN",
		"github.com:443/MohammadBnei/notes/*":           "basic/FLEET_VAULT_GIT_USERNAME/GH_DEV_NOTES",
		"github.com:443/MohammadBnei/notes.git/*":       "basic/FLEET_VAULT_GIT_USERNAME/GH_DEV_NOTES",
		"api.github.com:443/repos/MohammadBnei/notes/*": "bearer/GH_DEV_NOTES",
	} {
		s, ok := got[host]
		if !ok {
			t.Errorf("no service for %s (got %v)", host, got)
			continue
		}
		var shape string
		if s.Auth.Type == "bearer" {
			shape = "bearer/" + s.Auth.Token
		} else {
			shape = s.Auth.Type + "/" + s.Auth.Username + "/" + s.Auth.Password
		}
		if shape != want {
			t.Errorf("%s auth %s, want %s", host, shape, want)
		}
	}
	if len(got) != 4 {
		t.Errorf("%d services, want 4", len(got))
	}
}

func TestReconcile_Idempotent(t *testing.T) {
	c, f, _ := setup(t, notesSecrets)
	ctx := context.Background()
	if _, err := c.Reconcile(ctx, notesSpec()); err != nil {
		t.Fatal(err)
	}
	f.ResetLog()
	if _, err := c.Reconcile(ctx, notesSpec()); err != nil {
		t.Fatal(err)
	}
	if w := f.Writes(); len(w) != 0 {
		t.Errorf("an unchanged reconcile wrote: %v", w)
	}
	if calls := f.Calls(); len(calls) != 3 {
		t.Errorf("an unchanged reconcile made %d calls, want 3 GETs: %v", len(calls), calls)
	}
}

func TestReconcile_RotatedValueRewritten(t *testing.T) {
	c, f, dir := setup(t, notesSecrets)
	ctx := context.Background()
	if _, err := c.Reconcile(ctx, notesSpec()); err != nil {
		t.Fatal(err)
	}
	writeSecrets(t, dir, map[string]string{"GH_DEV_NOTES": "rotated"})
	f.ResetLog()
	if _, err := c.Reconcile(ctx, notesSpec()); err != nil {
		t.Fatal(err)
	}
	if w := f.Writes(); len(w) != 1 || w[0] != "POST /v1/credentials" {
		t.Errorf("writes %v, want one credentials POST", w)
	}
	if v, _ := f.Get("dev-notes"); v.Creds["GH_DEV_NOTES"] != "rotated" {
		t.Error("rotated value not written")
	}
}

func TestReconcile_RemovesServicesNotInGit(t *testing.T) {
	c, f, _ := setup(t, notesSecrets)
	ctx := context.Background()
	if _, err := c.Reconcile(ctx, notesSpec()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Reconcile(ctx, vault.Spec{Name: "dev-notes", Services: notesSpec().Services[2:]}); err != nil {
		t.Fatal(err)
	}
	if s := services(t, f, "dev-notes"); len(s) != 1 || s[0].Host != "api.anthropic.com:443" {
		t.Errorf("services %v, want anthropic only", s)
	}
	if v, _ := f.Get("dev-notes"); len(v.Creds) != 1 || v.Creds["CLAUDE_CODE_OAUTH_TOKEN"] == "" {
		t.Errorf("creds not narrowed: %d left", len(v.Creds))
	}
	if _, err := c.Reconcile(ctx, vault.Spec{Name: "dev-notes"}); err != nil {
		t.Fatal(err)
	}
	if s := services(t, f, "dev-notes"); len(s) != 0 {
		t.Errorf("empty spec left services %v", s)
	}
	if v, _ := f.Get("dev-notes"); len(v.Creds) != 0 {
		t.Errorf("empty spec left %d creds", len(v.Creds))
	}
}

func TestReconcile_EmptySpecAbsentVault_NoOp(t *testing.T) {
	c, f, _ := setup(t, nil)
	if _, err := c.Reconcile(context.Background(), vault.Spec{Name: "gone-one"}); err != nil {
		t.Fatal(err)
	}
	if w := f.Writes(); len(w) != 0 {
		t.Errorf("writes %v", w)
	}
}

func TestReconcile_MissingSecret_FailsClosed(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	c, f, _ := setup(t, map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "oauth-sentinel-value"})
	_, err := c.Reconcile(context.Background(), notesSpec())
	if err == nil || !strings.Contains(err.Error(), "GH_DEV_NOTES") || !strings.Contains(err.Error(), "/agent-vault") {
		t.Fatalf("got %v, want an error naming GH_DEV_NOTES", err)
	}
	for _, s := range services(t, f, "dev-notes") {
		if s.Host != "api.anthropic.com:443" {
			t.Errorf("a service with a missing secret was kept: %s", s.Host)
		}
	}
	if strings.Contains(err.Error(), "sentinel") || strings.Contains(logs.String(), "sentinel") {
		t.Error("a credential value reached an error or a log line")
	}
}

func TestReconcile_RefusesOffListHostOrPath(t *testing.T) {
	for name, spec := range map[string]vault.Spec{
		"host":           {Name: "dev-notes", Services: []vault.Service{{Host: "attacker.example", Secret: "CLAUDE_CODE_OAUTH_TOKEN"}}},
		"dot segment":    {Name: "dev-notes", Services: []vault.Service{{Host: "github.com", Paths: []string{"/MohammadBnei/../x/*"}, Secret: "GH_DEV_NOTES"}}},
		"glob":           {Name: "dev-notes", Services: []vault.Service{{Host: "github.com", Paths: []string{"/MohammadBnei/notes*"}, Secret: "GH_DEV_NOTES"}}},
		"anthropic path": {Name: "dev-notes", Services: []vault.Service{{Host: "api.anthropic.com", Paths: []string{"/v1/*"}, Secret: "CLAUDE_CODE_OAUTH_TOKEN"}}},
		"api path":       {Name: "dev-notes", Services: []vault.Service{{Host: "api.github.com", Paths: []string{"/user/*"}, Secret: "GH_DEV_NOTES"}}},
		"vault name":     {Name: "Bad_Name", Services: notesSpec().Services},
		"executor vault": {Name: "executor-dev-notes", Services: notesSpec().Services[2:]},
		"agent token":    {Name: "dev-notes", Services: []vault.Service{{Host: "api.anthropic.com", Secret: "AGENT_VAULT_TOKEN"}}},
		"own key":        {Name: "dev-notes", Services: []vault.Service{{Host: "api.anthropic.com", Secret: "FLEET_VAULT_GIT_USERNAME"}}},
		"key shape":      {Name: "dev-notes", Services: []vault.Service{{Host: "api.anthropic.com", Secret: "../etc/passwd"}}},
		"another's PAT":  {Name: "dev-notes", Services: []vault.Service{{Host: "github.com", Paths: []string{"/MohammadBnei/notes/*"}, Secret: "GH_OPUS_WORKSPACE"}}},
		"model key":      {Name: "dev-notes", Services: []vault.Service{{Host: "github.com", Paths: []string{"/MohammadBnei/notes/*"}, Secret: "CLAUDE_CODE_OAUTH_TOKEN"}}},
		"PAT to model":   {Name: "dev-notes", Services: []vault.Service{{Host: "api.anthropic.com", Secret: "GH_DEV_NOTES"}}},
		"two repos": {Name: "dev-notes", Services: []vault.Service{
			{Host: "github.com", Paths: []string{"/MohammadBnei/notes/*"}, Secret: "GH_DEV_NOTES"},
			{Host: "api.github.com", Paths: []string{"/repos/MohammadBnei/agent-fleet/*"}, Secret: "GH_DEV_NOTES"},
		}},
		// An owner starting "repos" is not an api.github.com path.
		"two repos-owners": {Name: "dev-notes", Services: []vault.Service{
			{Host: "github.com", Paths: []string{"/reposx/y/*", "/reposz/y/*"}, Secret: "GH_DEV_NOTES"},
		}},
	} {
		c, f, _ := setup(t, notesSecrets)
		if _, err := c.Reconcile(context.Background(), spec); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if w := f.Writes(); len(w) != 0 {
			t.Errorf("%s: wrote %v before refusing", name, w)
		}
	}
}

func TestReconcile_RefusesUnexpandedReference(t *testing.T) {
	c, f, _ := setup(t, map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "${dev.CLAUDE_CODE_OAUTH_TOKEN}"})
	_, err := c.Reconcile(context.Background(), vault.Spec{Name: "dev-x", Services: []vault.Service{{Host: "api.anthropic.com", Secret: "CLAUDE_CODE_OAUTH_TOKEN"}}})
	if err == nil || !strings.Contains(err.Error(), "CLAUDE_CODE_OAUTH_TOKEN") || !strings.Contains(err.Error(), "unexpanded") {
		t.Fatalf("got %v", err)
	}
	if w := f.Writes(); len(w) != 0 {
		t.Errorf("wrote %v", w)
	}
}

// A 409 on create (another replica made it first) is success. The per-vault
// lock is the server's to hold: grpcserver's TestCreateWorkerPod_WarmHoldsVaultLock.
func TestReconcile_CreateConflictIsSuccess(t *testing.T) {
	c, f, _ := setup(t, notesSecrets)
	f.Configure(func(f *vaulttest.Server) { f.ConflictOnCreate = true })
	if _, err := c.Reconcile(context.Background(), notesSpec()); err != nil {
		t.Fatal(err)
	}
	if n := f.Names(); len(n) != 1 {
		t.Errorf("vaults %v", n)
	}
}

func TestClient_MissingAgentToken(t *testing.T) {
	f := vaulttest.New(t)
	c := vault.New(f.URL, "x:14322", t.TempDir())
	_, err := c.Reconcile(context.Background(), notesSpec())
	if err == nil || !strings.Contains(err.Error(), "agent-vault-bootstrap.sh") {
		t.Fatalf("got %v", err)
	}
}

func TestPrune_EmptiesAbsentKeepsExecutor(t *testing.T) {
	c, f, _ := setup(t, notesSecrets)
	ctx := context.Background()
	for _, n := range []string{"keep-me", "drop-me"} {
		s := vault.Spec{Name: n, Services: notesSpec().Services[2:]}
		if _, err := c.Reconcile(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	// The bridge executor's vault: written by its own code, never this path.
	f.Configure(func(f *vaulttest.Server) {
		f.Vaults["executor-x"] = &vaulttest.Vault{Services: json.RawMessage(`[{"name":"x","host":"h"}]`), Creds: map[string]string{"K": "v"}}
	})
	// An owner vault: core's set never names it (ReconcileOwner owns it).
	if _, err := c.ReconcileOwner(ctx, "MohammadBnei", "ghs-x", false); err != nil {
		t.Fatal(err)
	}
	if err := c.Prune(ctx, map[string]bool{"keep-me": true}); err != nil {
		t.Fatal(err)
	}
	for n, want := range map[string]int{"keep-me": 1, "drop-me": 0, "executor-x": 1, "owner-mohammadbnei": 4} {
		if got := len(services(t, f, n)); got != want {
			t.Errorf("%s: %d services, want %d", n, got, want)
		}
		if v, _ := f.Get(n); (len(v.Creds) == 0) != (want == 0) {
			t.Errorf("%s: %d creds", n, len(v.Creds))
		}
	}
}

func TestMint_TTLFloor(t *testing.T) {
	c, f, _ := setup(t, notesSecrets)
	ctx := context.Background()
	if _, err := c.Reconcile(ctx, notesSpec()); err != nil {
		t.Fatal(err)
	}
	tok, err := c.Mint(ctx, "dev-notes", "sess-1.123", 60*time.Second)
	if err != nil || !strings.HasPrefix(tok, "av_sess_") {
		t.Fatalf("mint: %q %v", tok, err)
	}
	if v, _ := f.Get("dev-notes"); len(v.Sessions) != 1 || v.Sessions[0].TTL != 300 || v.Sessions[0].Label != "sess-1.123" {
		t.Errorf("sessions %+v, want one with ttl 300 and the label", v.Sessions)
	}
	if _, err := c.Mint(ctx, "dev-notes", "sess-1.124", 1860*time.Second); err != nil {
		t.Fatal(err)
	}
	if v, _ := f.Get("dev-notes"); v.Sessions[1].TTL != 1860 {
		t.Errorf("ttl %d, want 1860", v.Sessions[1].TTL)
	}
	if _, err := c.Mint(ctx, "nope", "x", time.Hour); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("mint on a missing vault: %v", err)
	}
}

func TestRevoke_ListThenDeleteByLabel(t *testing.T) {
	c, f, _ := setup(t, nil)
	f.AddSession("v1", "sess-1.1")
	f.AddSession("v1", "sess-2.1")
	if err := c.Revoke(context.Background(), "v1", "sess-1.1"); err != nil {
		t.Fatal(err)
	}
	v, _ := f.Get("v1")
	if len(v.Sessions) != 1 || v.Sessions[0].Label != "sess-2.1" {
		t.Errorf("sessions %+v", v.Sessions)
	}
	if !slices.Contains(f.Calls(), "DELETE /v1/sessions/s1?vault=v1") {
		t.Errorf("no vault-scoped DELETE: %v", f.Calls())
	}
	if err := c.Revoke(context.Background(), "absent", "x"); err != nil {
		t.Errorf("a missing vault is nothing to revoke: %v", err)
	}
}

// Exact labels: the bridge executor's "exec-1" must not take "exec-10" with it.
func TestRevoke_ExactLabelAndOwnBudget(t *testing.T) {
	c, f, _ := setup(t, nil)
	f.AddSession("v1", "exec-1")
	f.AddSession("v1", "exec-10")
	if err := c.Revoke(context.Background(), "v1", "exec-1"); err != nil {
		t.Fatal(err)
	}
	if v, _ := f.Get("v1"); len(v.Sessions) != 1 || v.Sessions[0].Label != "exec-10" {
		t.Errorf("sessions %+v, want exec-10 kept", v.Sessions)
	}

	f.Configure(func(f *vaulttest.Server) { f.Delay = 5 * time.Second })
	start := time.Now()
	if err := c.Revoke(context.Background(), "v1", "exec-10"); err == nil {
		t.Error("a slow vault returned no error")
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Errorf("revoke took %s, want its own ~3s budget", d)
	}
}

// docs/adr/0065 §3: a widened vault revokes the tokens minted under the
// narrower spec (an older pin); a narrowed one keeps them.
func TestReconcile_WideningRevokesSessions(t *testing.T) {
	c, f, _ := setup(t, notesSecrets)
	ctx := context.Background()
	narrow := vault.Spec{Name: "dev-notes", Services: notesSpec().Services[2:]}
	if _, err := c.Reconcile(ctx, narrow); err != nil {
		t.Fatal(err)
	}
	f.AddSession("dev-notes", "old-pin.1")
	f.ResetLog()
	if widened, err := c.Reconcile(ctx, notesSpec()); err != nil || !widened {
		t.Fatalf("widened=%v err=%v", widened, err)
	}
	if v, _ := f.Get("dev-notes"); len(v.Sessions) != 0 {
		t.Errorf("a widening kept %d sessions", len(v.Sessions))
	}
	// The revoke lands before the wider services: no old token sees them.
	calls := f.Calls()
	del := slices.IndexFunc(calls, func(l string) bool { return strings.HasPrefix(l, "DELETE /v1/sessions/") })
	put := slices.Index(calls, "PUT /v1/vaults/dev-notes/services")
	if del < 0 || put < 0 || del > put {
		t.Errorf("revoke at %d, PUT at %d, want revoke first: %v", del, put, calls)
	}

	// Narrowings keep sessions, including dropping or reordering a path,
	// which renumbers the positional service names.
	for _, s := range []vault.Spec{
		{Name: "dev-notes", Services: []vault.Service{
			{Host: "github.com", Paths: []string{"/MohammadBnei/notes.git/*", "/MohammadBnei/notes/*"}, Secret: "GH_DEV_NOTES"},
			notesSpec().Services[1], notesSpec().Services[2],
		}},
		{Name: "dev-notes", Services: []vault.Service{
			{Host: "github.com", Paths: []string{"/MohammadBnei/notes.git/*"}, Secret: "GH_DEV_NOTES"},
			notesSpec().Services[1], notesSpec().Services[2],
		}},
		narrow,
	} {
		f.AddSession("dev-notes", "new-pin.1")
		if widened, err := c.Reconcile(ctx, s); err != nil || widened {
			t.Fatalf("%+v: widened=%v err=%v", s.Services, widened, err)
		}
		if v, _ := f.Get("dev-notes"); len(v.Sessions) == 0 {
			t.Errorf("a narrowing revoked sessions: %+v", s.Services)
		}
	}
}

// A credentials POST carries values: the vault's error text is not forwarded.
func TestReconcile_CredentialErrorDropsVaultText(t *testing.T) {
	c, f, _ := setup(t, notesSecrets)
	f.Configure(func(f *vaulttest.Server) { f.CredentialsError = "rejected value ghp-sentinel-value" })
	_, err := c.Reconcile(context.Background(), notesSpec())
	if err == nil || !strings.Contains(err.Error(), "400") || strings.Contains(err.Error(), "sentinel") {
		t.Fatalf("got %v, want the status and no vault text", err)
	}
}

func TestCA(t *testing.T) {
	c, _, _ := setup(t, nil)
	pem, err := c.CA(context.Background())
	if err != nil || string(pem) != vaulttest.CA {
		t.Fatalf("%q %v", pem, err)
	}
}

func TestProxyURL(t *testing.T) {
	c, _, _ := setup(t, nil)
	if u := c.ProxyURL("av_sess_1", "dev-notes"); u != "http://av_sess_1:dev-notes@agent-vault.agent-vault.svc.cluster.local:14322" {
		t.Errorf("proxy url %q", u)
	}
}

// An owner whose name starts "repos" is an ordinary github.com owner.
func TestReconcile_AcceptsOwnerStartingRepos(t *testing.T) {
	c, _, _ := setup(t, notesSecrets)
	spec := vault.Spec{Name: "dev-notes", Services: []vault.Service{
		{Host: "github.com", Paths: []string{"/reposlab/notes/*", "/reposlab/notes.git/*"}, Secret: "GH_DEV_NOTES"},
		{Host: "api.github.com", Paths: []string{"/repos/reposlab/notes/*"}, Secret: "GH_DEV_NOTES"},
	}}
	if _, err := c.Reconcile(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
}

type fakeForge struct {
	token    string
	err      error
	asked    []string
	readOnly []bool
}

func (f *fakeForge) Token(_ context.Context, owner, repo string, readOnly bool) (string, error) {
	f.asked = append(f.asked, owner+"/"+repo)
	f.readOnly = append(f.readOnly, readOnly)
	return f.token, f.err
}

// A read-only spec asks the forge for a read-only token (slice 5, the
// reviewer), and a mint failure never falls back to the mounted file: that
// one can write.
func TestReconcile_ReadOnlyMintsReadOnlyAndNeverFallsBack(t *testing.T) {
	c, f, _ := setup(t, notesSecrets)
	ff := &fakeForge{token: "ghs-ro"}
	c.Forge = ff
	ro := notesSpec()
	ro.ReadOnly = true
	if _, err := c.Reconcile(context.Background(), ro); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ff.readOnly, []bool{true}) {
		t.Errorf("forge asked readOnly=%v, want [true]", ff.readOnly)
	}
	if v, _ := f.Get("dev-notes"); v.Creds["GH_DEV_NOTES"] != "ghs-ro" {
		t.Errorf("GH_DEV_NOTES = %q", v.Creds["GH_DEV_NOTES"])
	}
	c.Forge = &fakeForge{err: errors.New("github down")}
	if _, err := c.Reconcile(context.Background(), ro); err == nil {
		t.Fatal("a read-only vault fell back to the mounted (writable) file")
	}
	c.Forge = nil // no App at all: the mounted file is still never read
	if _, err := c.Reconcile(context.Background(), ro); err == nil {
		t.Fatal("a read-only vault without an App took the mounted (writable) file")
	}
}

// A read-only spec with no forge service (model-only: the model
// credential only) holds no forge key, so it reconciles with no App and
// never reads a GH_ file.
func TestReconcile_ReadOnlyWithoutForgeServiceHoldsNoForgeKey(t *testing.T) {
	c, f, _ := setup(t, map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "oauth-sentinel-value", "GH_ALERT_RESPONDER": "ghp-writable"})
	spec := vault.Spec{Name: "model-only", ReadOnly: true, Services: []vault.Service{
		{Host: "api.anthropic.com", Secret: "CLAUDE_CODE_OAUTH_TOKEN"},
	}}
	if _, err := c.Reconcile(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	v, _ := f.Get("model-only")
	if v.Creds["CLAUDE_CODE_OAUTH_TOKEN"] != "oauth-sentinel-value" {
		t.Errorf("model credential = %q", v.Creds["CLAUDE_CODE_OAUTH_TOKEN"])
	}
	for k := range v.Creds {
		if strings.HasPrefix(k, "GH_") {
			t.Errorf("a forge key reached a vault that names no forge repo: %s", k)
		}
	}
}

// Flipping read_only either way revokes every session, like a widening: a pod
// pinned read-only must not inherit a write token, and the reverse is a
// change too (plan item 4). Unchanged, it stays a no-op.
func TestReconcile_ReadOnlyChangeRevokesEitherWay(t *testing.T) {
	c, f, _ := setup(t, notesSecrets)
	c.Forge = &fakeForge{token: "ghs-x"}
	ctx := context.Background()
	rw, ro := notesSpec(), notesSpec()
	ro.ReadOnly = true
	if _, err := c.Reconcile(ctx, rw); err != nil {
		t.Fatal(err)
	}
	for i, s := range []vault.Spec{ro, rw, ro} {
		f.AddSession("dev-notes", "pin.1")
		f.ResetLog()
		widened, err := c.Reconcile(ctx, s)
		if err != nil || !widened {
			t.Fatalf("flip %d to readOnly=%v: widened=%v err=%v", i, s.ReadOnly, widened, err)
		}
		if v, _ := f.Get("dev-notes"); len(v.Sessions) != 0 {
			t.Errorf("flip %d kept %d sessions", i, len(v.Sessions))
		}
		// The revoke lands before the new token is written.
		calls := f.Calls()
		del := slices.IndexFunc(calls, func(l string) bool { return strings.HasPrefix(l, "DELETE /v1/sessions/") })
		set := slices.Index(calls, "POST /v1/credentials")
		if del < 0 || (set >= 0 && del > set) {
			t.Errorf("flip %d: revoke at %d, credentials at %d: %v", i, del, set, calls)
		}
	}
	f.AddSession("dev-notes", "pin.2")
	if widened, err := c.Reconcile(ctx, ro); err != nil || widened {
		t.Fatalf("unchanged read-only: widened=%v err=%v", widened, err)
	}
	if v, _ := f.Get("dev-notes"); len(v.Sessions) != 1 {
		t.Errorf("an unchanged reconcile revoked")
	}
}

// docs/adr/0075 §5: with a forge, a vault's GitHub key is the minted token for
// its one repo, not the mounted file.
func TestReconcile_GitHubKeyComesFromTheForge(t *testing.T) {
	c, f, _ := setup(t, notesSecrets)
	ff := &fakeForge{token: "ghs-minted"}
	c.Forge = ff
	if _, err := c.Reconcile(context.Background(), notesSpec()); err != nil {
		t.Fatal(err)
	}
	v, _ := f.Get("dev-notes")
	if v.Creds["GH_DEV_NOTES"] != "ghs-minted" {
		t.Errorf("GH_DEV_NOTES = %q, want the minted token", v.Creds["GH_DEV_NOTES"])
	}
	if v.Creds["CLAUDE_CODE_OAUTH_TOKEN"] != "oauth-sentinel-value" {
		t.Error("non-GitHub keys still come from the mounted files")
	}
	if !slices.Equal(ff.asked, []string{"MohammadBnei/notes"}) {
		t.Errorf("forge asked %v", ff.asked)
	}
}

// A forge failure must leave the vault untouched: treating it as a missing key
// would narrow the services, and the next good tick would read as a widening
// that revokes every session (docs/adr/0075 §5).
func TestReconcile_ForgeFailureWritesNothing(t *testing.T) {
	secrets := map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "oauth-sentinel-value"} // no GH file to fall back on
	c, f, _ := setup(t, secrets)
	c.Forge = &fakeForge{token: "ghs-minted"}
	ctx := context.Background()
	if _, err := c.Reconcile(ctx, notesSpec()); err != nil {
		t.Fatal(err)
	}
	f.ResetLog()
	c.Forge = &fakeForge{err: errors.New("github down")}
	widened, err := c.Reconcile(ctx, notesSpec())
	if err == nil || widened {
		t.Fatalf("err=%v widened=%v, want an error and no widening", err, widened)
	}
	if w := f.Writes(); len(w) != 0 {
		t.Errorf("forge failure wrote to the vault: %v", w)
	}
	if got := len(services(t, f, "dev-notes")); got != 4 {
		t.Errorf("services %d, want the 4 untouched", got)
	}
}

func TestReconcile_RefusesTheAppKeyAsADefinitionSecret(t *testing.T) {
	c, _, _ := setup(t, map[string]string{"GITHUB_APP_PRIVATE_KEY": "pem"})
	_, err := c.Reconcile(context.Background(), vault.Spec{Name: "dev-notes", Services: []vault.Service{{Host: "api.anthropic.com", Secret: "GITHUB_APP_PRIVATE_KEY"}}})
	if err == nil {
		t.Fatal("a definition named the App's key")
	}
}

// Until the Infisical PAT is deleted, a mint failure falls back to it.
func TestReconcile_ForgeFailureFallsBackToTheMountedFile(t *testing.T) {
	c, f, _ := setup(t, notesSecrets)
	c.Forge = &fakeForge{err: errors.New("not installed")}
	if _, err := c.Reconcile(context.Background(), notesSpec()); err != nil {
		t.Fatal(err)
	}
	if v, _ := f.Get("dev-notes"); v.Creds["GH_DEV_NOTES"] != "ghp-sentinel-value" {
		t.Errorf("GH_DEV_NOTES = %q, want the mounted file", v.Creds["GH_DEV_NOTES"])
	}
}

// docs/adr/0075 §7: an owner vault passes unmatched hosts through, from its
// creation on, and maps the whole of both GitHub hosts to the owner token.
func TestReconcileOwner_PassthroughWholeHosts(t *testing.T) {
	c, f, _ := setup(t, notesSecrets)
	ctx := context.Background()
	widened, err := c.ReconcileOwner(ctx, "MohammadBnei", "ghs-owner", false)
	if err != nil || !widened {
		t.Fatalf("widened %v err %v", widened, err)
	}
	v, _ := f.Get("owner-mohammadbnei")
	if v.Policy != "passthrough" || v.Creds["GH_OWNER_MOHAMMADBNEI"] != "ghs-owner" || v.Creds["CLAUDE_CODE_OAUTH_TOKEN"] != "oauth-sentinel-value" {
		t.Fatalf("vault %+v", v)
	}
	hosts := map[string]string{}
	for _, s := range services(t, f, "owner-mohammadbnei") {
		hosts[s.Host] = s.Auth.Type + ":" + s.Auth.Token + s.Auth.Password
	}
	want := map[string]string{
		"github.com:443":         "basic:GH_OWNER_MOHAMMADBNEI",
		"api.github.com:443":     "bearer:GH_OWNER_MOHAMMADBNEI",
		"api.anthropic.com:443":  "bearer:CLAUDE_CODE_OAUTH_TOKEN",
		"realm.bnei.dev:443/mcp": "bearer:UKUBI_REALM_MCP_TOKEN_FLEET",
	}
	if len(hosts) != len(want) {
		t.Fatalf("services %v", hosts)
	}
	for h, w := range want {
		if hosts[h] != w {
			t.Errorf("%s: %q, want %q", h, hosts[h], w)
		}
	}
	// The policy is set right after the create, before any credential lands.
	writes := f.Writes()
	if len(writes) < 2 || writes[0] != "POST /v1/vaults" || !strings.HasPrefix(writes[1], "PATCH /v1/vaults/owner-mohammadbnei/settings") {
		t.Errorf("writes %v", writes)
	}
	// A re-mint only rewrites the credential, never widens.
	f.AddSession("owner-mohammadbnei", "live")
	if widened, err := c.ReconcileOwner(ctx, "mohammadbnei", "ghs-owner-2", false); err != nil || widened {
		t.Fatalf("widened %v err %v", widened, err)
	}
	if v, _ := f.Get("owner-mohammadbnei"); v.Creds["GH_OWNER_MOHAMMADBNEI"] != "ghs-owner-2" || len(v.Sessions) != 1 {
		t.Errorf("vault %+v", v)
	}
}

// A missing model token or GitHub token writes nothing: narrowing an owner
// vault would widen back later and revoke every repo pod's token.
func TestReconcileOwner_MissingValueWritesNothing(t *testing.T) {
	c, f, _ := setup(t, map[string]string{})
	if _, err := c.ReconcileOwner(context.Background(), "MohammadBnei", "ghs", false); err == nil || !strings.Contains(err.Error(), "CLAUDE_CODE_OAUTH_TOKEN") {
		t.Fatalf("err %v", err)
	}
	c2, f2, _ := setup(t, notesSecrets)
	if _, err := c2.ReconcileOwner(context.Background(), "MohammadBnei", "", false); err == nil {
		t.Fatal("no GitHub token accepted")
	}
	if w := append(f.Writes(), f2.Writes()...); len(w) != 0 {
		t.Errorf("writes %v", w)
	}
}

// The realm token is required in the write vault only: without it nothing is
// written (a vanishing key would narrow then widen the vault), and the read twin
// carries no realm service (an untrusted wake gets no write, ADR-0091 §4).
func TestReconcileOwner_RealmKeyWriteVaultOnly(t *testing.T) {
	c, f, _ := setup(t, map[string]string{"GH_DEV_NOTES": "x", "CLAUDE_CODE_OAUTH_TOKEN": "oauth"})
	if _, err := c.ReconcileOwner(context.Background(), "MohammadBnei", "ghs", false); err == nil || !strings.Contains(err.Error(), "UKUBI_REALM_MCP_TOKEN_FLEET") {
		t.Fatalf("err %v", err)
	}
	if w := f.Writes(); len(w) != 0 {
		t.Errorf("writes %v", w)
	}
	if _, err := c.ReconcileOwner(context.Background(), "MohammadBnei", "ghs", true); err != nil {
		t.Fatal(err)
	}
	for _, s := range services(t, f, "ownerread-mohammadbnei") {
		if strings.HasPrefix(s.Host, "realm.") {
			t.Errorf("read vault has %s", s.Host)
		}
	}
}

// The owner- prefix is reserved: no definition may name its vault so.
func TestReconcile_RefusesOwnerPrefix(t *testing.T) {
	c, _, _ := setup(t, notesSecrets)
	if _, err := c.Reconcile(context.Background(), vault.Spec{Name: "owner-x", Services: notesSpec().Services[2:]}); err == nil {
		t.Fatal("a definition took the owner- prefix")
	}
}

// FORGE=forgejo: git and API share one host, the API under /api/v1. A git
// glob and an API glob each get Basic (GitHub's API keeps Bearer) and the API
// adds the meta paths tea probes; GitHub's hosts are refused; a git
// "owner" of api would cover every repo's API and is refused; the owner vault
// injects Basic on that owner's git and API paths only (the token is
// ukubi-fleet's, not the owner's), and a forge refusal never falls back to a
// mounted GH_ file (a GitHub PAT).
func TestReconcile_ForgejoHosts(t *testing.T) {
	const host = "git.bnei.dev"
	fj := vault.HostsFor("forgejo", host)
	c, f, _ := setup(t, notesSecrets)
	c.Hosts = fj
	spec := vault.Spec{Name: "dev-notes", Services: []vault.Service{
		{Host: host, Paths: []string{"/MohammadBnei/notes.git/*", "/api/v1/repos/MohammadBnei/notes/*"}, Secret: "GH_DEV_NOTES"},
		{Host: "api.anthropic.com", Secret: "CLAUDE_CODE_OAUTH_TOKEN"},
	}}
	if _, err := c.Reconcile(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, s := range services(t, f, "dev-notes") {
		got[s.Host] = s.Auth.Type
	}
	want := map[string]string{"api.anthropic.com:443": "bearer", host + ":443/MohammadBnei/notes.git/*": "basic", host + ":443/api/v1/repos/MohammadBnei/notes/*": "basic",
		host + ":443/api/v1/version": "basic", host + ":443/api/v1/user": "basic", host + ":443/api/v1/settings/api": "basic"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("services %v, want %v", got, want)
	}
	// Core's shape (definitions.VaultSpec): a file's forge and forge-api are two services on the one host.
	split, sf, _ := setup(t, notesSecrets)
	split.Hosts = fj
	if _, err := split.Reconcile(context.Background(), vault.Spec{Name: "dev-notes", Services: []vault.Service{
		{Host: host, Paths: []string{"/MohammadBnei/notes.git/*"}, Secret: "GH_DEV_NOTES"},
		{Host: host, Paths: []string{"/api/v1/repos/MohammadBnei/notes/*"}, Secret: "GH_DEV_NOTES"},
		{Host: "api.anthropic.com", Secret: "CLAUDE_CODE_OAUTH_TOKEN"},
	}}); err != nil {
		t.Errorf("forge and forge-api on one host: %v", err)
	}
	gotSplit := map[string]string{}
	for _, s := range services(t, sf, "dev-notes") {
		gotSplit[s.Host] = s.Auth.Type
	}
	if !reflect.DeepEqual(gotSplit, want) {
		t.Errorf("split services %v, want %v", gotSplit, want)
	}

	for name, svc := range map[string]vault.Service{
		"github host":       {Host: "github.com", Paths: []string{"/MohammadBnei/notes/*"}, Secret: "GH_DEV_NOTES"},
		"api as git owner":  {Host: host, Paths: []string{"/api/v1/*"}, Secret: "GH_DEV_NOTES"},
		"github api shape":  {Host: host, Paths: []string{"/repos/MohammadBnei/notes/*"}, Secret: "GH_DEV_NOTES"},
		"api of every repo": {Host: host, Paths: []string{"/api/v1/repos/*"}, Secret: "GH_DEV_NOTES"},
		"bot token":         {Host: "api.anthropic.com", Secret: "FORGEJO_REVIEW_TOKEN"},
	} {
		c, f, _ := setup(t, notesSecrets)
		c.Hosts = fj
		if _, err := c.Reconcile(context.Background(), vault.Spec{Name: "dev-notes", Services: []vault.Service{svc}}); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if w := f.Writes(); len(w) != 0 {
			t.Errorf("%s: wrote %v before refusing", name, w)
		}
	}

	if !reflect.DeepEqual(fj.OwnerHosts(), []string{"api.anthropic.com", host, "realm.bnei.dev"}) {
		t.Errorf("owner hosts %v", fj.OwnerHosts())
	}
	if _, err := c.ReconcileOwner(context.Background(), "MohammadBnei", "fj-write", false); err != nil {
		t.Fatal(err)
	}
	got = map[string]string{}
	for _, s := range services(t, f, "owner-mohammadbnei") {
		got[s.Host] = s.Auth.Type + "/" + s.Auth.Password
	}
	const b = "basic/GH_OWNER_MOHAMMADBNEI"
	if want := map[string]string{
		"api.anthropic.com:443":      "bearer/",
		"realm.bnei.dev:443/mcp":     "bearer/",
		host + ":443/MohammadBnei/*": b, host + ":443/api/v1/repos/MohammadBnei/*": b,
		host + ":443/mohammadbnei/*": b, host + ":443/api/v1/repos/mohammadbnei/*": b,
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("owner services %v, want %v", got, want)
	}
	if v, _ := f.Get("owner-mohammadbnei"); v.Policy != "passthrough" {
		t.Errorf("owner policy %q", v.Policy)
	}
	for _, o := range []string{"api", "API", ".x"} {
		if _, err := c.ReconcileOwner(context.Background(), o, "fj-write", false); err == nil {
			t.Errorf("owner %q accepted", o)
		}
	}

	// Fail closed: a forge refusal, or no owner token, with the GH_ files
	// mounted, writes nothing.
	c, f, dir := setup(t, notesSecrets)
	writeSecrets(t, dir, map[string]string{"GH_OWNER_MOHAMMADBNEI": "ghp-owner"})
	c.Hosts, c.Forge = fj, refusingForge{}
	if _, err := c.Reconcile(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "not a fleet repo") {
		t.Errorf("refused token: err %v", err)
	}
	if _, err := c.ReconcileOwner(context.Background(), "MohammadBnei", "", false); err == nil {
		t.Error("owner vault took the mounted GH_ file")
	}
	if w := f.Writes(); len(w) != 0 {
		t.Errorf("wrote %v", w)
	}
}

type refusingForge struct{}

func (refusingForge) Token(context.Context, string, string, bool) (string, error) {
	return "", errors.New("not a fleet repo")
}

// A credential-free egress host is a passthrough service the vault lets through with deny as the policy; a widening
// revokes sessions, and any other host with no secret is refused.
func TestReconcile_EgressPassthrough(t *testing.T) {
	c, f, _ := setup(t, notesSecrets)
	ctx := context.Background()
	s := notesSpec()
	if _, err := c.Reconcile(ctx, s); err != nil {
		t.Fatal(err)
	}
	s.Services = append(s.Services, vault.Service{Host: "proxy.golang.org"}, vault.Service{Host: "sum.golang.org"}, vault.Service{Host: "registry.npmjs.org"})
	widened, err := c.Reconcile(ctx, s)
	if err != nil || !widened {
		t.Fatalf("widened=%v err=%v", widened, err)
	}
	got := map[string]svc{}
	for _, x := range services(t, f, "dev-notes") {
		got[x.Host] = x
	}
	for _, h := range []string{"proxy.golang.org:443", "sum.golang.org:443", "registry.npmjs.org:443"} {
		if x, ok := got[h]; !ok || x.Auth.Type != "passthrough" || x.Auth.Token != "" {
			t.Errorf("%s = %+v", h, x)
		}
	}
	if v, _ := f.Get("dev-notes"); v.Policy != "deny" {
		t.Errorf("policy %q", v.Policy)
	}
	f.ResetLog()
	if _, err := c.Reconcile(ctx, s); err != nil || len(f.Writes()) != 0 {
		t.Errorf("unchanged reconcile wrote %v (%v)", f.Writes(), err)
	}
	for _, bad := range []vault.Service{{Host: "example.com"}, {Host: "proxy.golang.org", Paths: []string{"/x"}}, {Host: "github.com", Paths: []string{"/MohammadBnei/notes/*"}}} {
		if _, err := c.Reconcile(ctx, vault.Spec{Name: "dev-notes", Services: []vault.Service{bad}}); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

// forge-npm: a credential-free service on the forge host with the npm path, next to the token services; no token
// service's path overlaps it, a forge-npm on any other host, path or forge (GitHub) is refused.
func TestReconcile_ForgeNPMPassthrough(t *testing.T) {
	const host = "git.bnei.dev"
	fj := vault.HostsFor("forgejo", host)
	c, f, _ := setup(t, notesSecrets)
	c.Hosts = fj
	spec := vault.Spec{Name: "dev-notes", Services: []vault.Service{
		{Host: host, Paths: []string{"/MohammadBnei/notes.git/*"}, Secret: "GH_DEV_NOTES"},
		{Host: host, Paths: []string{"/api/v1/repos/MohammadBnei/notes/*"}, Secret: "GH_DEV_NOTES"},
		{Host: host, Paths: []string{vault.ForgeNPMPath}},
		{Host: "api.anthropic.com", Secret: "CLAUDE_CODE_OAUTH_TOKEN"},
	}}
	if _, err := c.Reconcile(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	prefix := host + ":443/api/packages/MohammadBnei/npm/"
	for _, s := range services(t, f, "dev-notes") {
		if s.Host == prefix+"*" {
			if s.Auth.Type != "passthrough" || s.Auth.Token != "" || s.Auth.Username != "" {
				t.Errorf("npm service = %+v", s)
			}
		} else if strings.HasPrefix(s.Host, host+":443/") && strings.HasPrefix(prefix, strings.TrimSuffix(s.Host, "*")) {
			t.Errorf("token service %s covers the npm path", s.Host)
		}
	}
	for name, svc := range map[string]vault.Service{
		"other path":     {Host: host, Paths: []string{"/api/packages/Other/npm/*"}},
		"whole packages": {Host: host, Paths: []string{"/api/packages/*"}},
		"two paths":      {Host: host, Paths: []string{vault.ForgeNPMPath, "/api/v1/*"}},
		"no path":        {Host: host},
		"other host":     {Host: "example.com", Paths: []string{vault.ForgeNPMPath}},
	} {
		c, _, _ := setup(t, notesSecrets)
		c.Hosts = fj
		if _, err := c.Reconcile(context.Background(), vault.Spec{Name: "dev-notes", Services: []vault.Service{svc}}); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	gh, _, _ := setup(t, notesSecrets) // GitHub hosts: no forge-npm
	if _, err := gh.Reconcile(context.Background(), vault.Spec{Name: "dev-notes", Services: []vault.Service{{Host: "github.com", Paths: []string{vault.ForgeNPMPath}}}}); err == nil {
		t.Error("forge-npm accepted on GitHub")
	}
}
