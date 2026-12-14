// Package vault is the provisioner's Agent Vault client (docs/adr/0065). It
// holds the fleet's only vault credential, a member-role agent token, and
// reads every credential value from the provisioner's own mounted Secret:
// core sends key names, never values.
package vault

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// TokenKey is the agent token's file in SecretsDir.
const TokenKey = "AGENT_VAULT_TOKEN"

// gitUsernameKey holds "x-access-token" for basic git auth. FLEET_VAULT_ is
// the provisioner's own prefix: a definition may never name one.
const gitUsernameKey = "FLEET_VAULT_GIT_USERNAME"

// readOnlyKey marks a vault whose GitHub key was minted read-only. Kept in the
// vault, not in memory, so a flip after a restart still revokes.
const readOnlyKey = "FLEET_VAULT_READ_ONLY"

// revokeBudget bounds every revoke: best-effort, the token's TTL bounds a miss.
const revokeBudget = 3 * time.Second

// MinTTL is the vault's floor on a session token's TTL, and so a definition
// pod's shortest lifetime.
const MinTTL = 300 * time.Second

type Client struct {
	API        string // http://agent-vault.agent-vault.svc.cluster.local:14321
	Proxy      string // agent-vault.agent-vault.svc.cluster.local:14322
	SecretsDir string // the mounted Secret: AGENT_VAULT_TOKEN + credential values
	HTTP       *http.Client
	// Forge, when set, supplies each vault's GitHub key: a token minted for
	// the vault's one repo (docs/adr/0075 §5). Nil reads it from SecretsDir.
	Forge Forge
	// Hosts is where the forge serves git and its API (FORGE_URL): GitHub
	// unless main sets it.
	Hosts Hosts

	mu    sync.Mutex
	set   map[string]map[string][32]byte // vault -> key -> sha256 of the value last written
	locks map[string]*sync.Mutex
}

func New(api, proxy, secretsDir string) *Client {
	return &Client{
		API: strings.TrimSuffix(api, "/"), Proxy: proxy, SecretsDir: secretsDir,
		HTTP: &http.Client{Timeout: 10 * time.Second}, Hosts: GitHub,
		set: map[string]map[string][32]byte{}, locks: map[string]*sync.Mutex{},
	}
}

// Forge supplies repo-scoped credentials: forge.Forge's Token, the one call
// the vault makes (internal/github mints one, internal/forgejo reads a file).
type Forge interface {
	Token(ctx context.Context, owner, repo string, readOnly bool) (string, error)
}

// Spec is one vault's desired state (a definition's credentials). ReadOnly
// (git.mode none) mints its GitHub key read-only.
type Spec struct {
	Name     string
	Services []Service
	ReadOnly bool
}

type Service struct {
	Host   string
	Paths  []string
	Secret string
}

// service and auth are Agent Vault's wire shapes (broker.Service, v0.40.0:
// host is "host/path" joined both ways: ingest splits it, broker.Service's
// MarshalJSON rejoins it on GET; credential fields are KEY names).
type service struct {
	Name string `json:"name"`
	Host string `json:"host"`
	Auth auth   `json:"auth"`
}

type auth struct {
	Type     string `json:"type"`
	Token    string `json:"token,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

// gitAuth is basic x-access-token:<PAT>. Picked by a wire check
// (docs/adr/0065 §2, 2026-10-19): github.com's info/refs?service=
// git-receive-pack answered 200 to Basic and 401 to Bearer with the same
// valid token, and git ls-remote went through a v0.40.0 vault with this shape.
// TestReconcile_CreatesVaultServicesPolicyCredentials pins the shape.
func gitAuth(key string) auth {
	return auth{Type: "basic", Username: gitUsernameKey, Password: key}
}

// The trust boundary: core's spec is re-checked here, so a buggy or
// compromised core cannot point a credential at another host, another repo
// or another vault's key. Ported from the core definitions loader, since deleted (separate
// module): anchored, exactly one trailing "/*", no "." / ".." segment (the
// vault matches by prefix, unnormalised), one <owner>/<repo> per vault, and
// a GitHub key bound to its vault by name (GitHubKey).
var (
	vaultNameRe = regexp.MustCompile(`^[a-z0-9-]{3,64}$`)
	keyRe       = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	gitPath     = regexp.MustCompile(`^/([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)/\*$`)
	apiPath     = regexp.MustCompile(`^/repos/([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)/\*$`)
	referenceRe = regexp.MustCompile(`^\$\{.*\}$`)
	ownerSegRe  = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9_.-]*$`)
)

// Hosts is where a forge serves git and its API: GitHub's two hosts, or one
// Forgejo host with its API under APIPrefix.
type Hosts struct{ Git, API, APIPrefix string }

// GitHub is github.com's hosts, a Client's default.
var GitHub = Hosts{Git: "github.com", API: "api.github.com"}

// HostsFor is the hosts of forge (FORGE) at host (FORGE_URL's): GitHub's
// two, whatever host says (config.Load holds FORGE=github to github.com), or
// one Forgejo host.
func HostsFor(forge, host string) Hosts {
	if forge == "github" {
		return GitHub
	}
	return Hosts{Git: host, API: host, APIPrefix: "/api/v1"}
}

// OwnerHosts are the hosts an owner vault injects on, all on :443. Repo
// pods send only these to the vault; the rest goes direct (sidecar/internal/
// egress).
func (h Hosts) OwnerHosts() []string {
	return slices.Compact([]string{"api.anthropic.com", h.Git, h.API, RealmHost})
}

// repoOf is the <owner>/<repo> an exact repo glob on host names, and whether
// it is an API path: /<owner>/<repo>[.git]/* on the git host,
// <APIPrefix>/repos/<owner>/<repo>/* on the API host. No "." / ".." segment:
// the vault matches by prefix, unnormalised. On a shared host the git owner
// cannot be the API's first segment: /api/v1/* would cover every repo.
func (h Hosts) repoOf(host, p string) (owner, repo string, api, ok bool) {
	seg := strings.Split(p, "/")
	if slices.Contains(seg, ".") || slices.Contains(seg, "..") {
		return "", "", false, false
	}
	if rest, found := strings.CutPrefix(p, h.APIPrefix); host == h.API && found {
		if m := apiPath.FindStringSubmatch(rest); m != nil {
			return m[1], m[2], true, true
		}
	}
	if m := gitPath.FindStringSubmatch(p); host == h.Git && m != nil {
		if h.Git == h.API && h.APIPrefix != "" && m[1] == strings.Split(h.APIPrefix, "/")[1] {
			return "", "", false, false
		}
		return m[1], strings.TrimSuffix(m[2], ".git"), false, true
	}
	return "", "", false, false
}

// GitHubKey is the only secret key a vault's GitHub services may name:
// "GH_" + the vault name upper-snaked (dev-notes -> GH_DEV_NOTES). Core's
// validator enforces the same, so core cannot hand one vault another's PAT.
func GitHubKey(vault string) string {
	return "GH_" + strings.ToUpper(strings.ReplaceAll(vault, "-", "_"))
}

// OwnerPrefix names a repo pods' vault, one per GitHub account
// (docs/adr/0075 §7). Reserved like "executor-": no definition may take it,
// and Prune skips it.
const OwnerPrefix = "owner-"

// OwnerVault is owner's vault name. Logins are case-insensitive on GitHub.
func OwnerVault(owner string) string { return OwnerPrefix + strings.ToLower(owner) }

// OwnerReadPrefix names owner's read-only vault (docs/adr/0091 §4): the write
// vault's twin, for sessions without C and for reviewers. Not "owner-<x>-read":
// an owner named "x-read" would own that name. Reserved like OwnerPrefix.
const OwnerReadPrefix = "ownerread-"

// OwnerReadVault is owner's read-only vault name.
func OwnerReadVault(owner string) string { return OwnerReadPrefix + strings.ToLower(owner) }

func reservedPrefix(name string) bool {
	return strings.HasPrefix(name, "executor-") || strings.HasPrefix(name, OwnerPrefix) || strings.HasPrefix(name, OwnerReadPrefix)
}

// oauthKey is the model token every owner vault injects: the same mounted key
// the definitions name.
const oauthKey = "CLAUDE_CODE_OAUTH_TOKEN"

// RealmHost is the ukubi realm's public host; the write owner vault injects
// realmKey on its /mcp path (docs/adr/0083 amendment 2026-12-14). The read
// vault lists no service for it: it passes through bare and the realm answers 401.
const (
	RealmHost = "realm.bnei.dev"
	realmKey  = "UKUBI_REALM_MCP_TOKEN_FLEET"
)

// EgressHosts are the hosts a definition may open with no credential (core's credentials.egress, docs/adr/0065
// amendment 2026-12-08): a service with no secret and no paths renders as a passthrough one.
var EgressHosts = []string{"proxy.golang.org", "sum.golang.org", "registry.npmjs.org"}

// ForgeNPMPath is the one path a credential-free service may open on the forge host: the Forgejo npm registry
// (core's credentials.egress entry "forge-npm", docs/adr/0065 amendment 2026-12-08). It sits outside every path
// a forge token service can hold (git globs are /<owner>/<repo>/* with owner "api" refused, API ones /api/v1/...),
// so the bot token never reaches it. Passthrough sends no credential, so a publish is refused by the forge.
const ForgeNPMPath = "/api/packages/MohammadBnei/npm/*"

// forgeNPM reports whether svc is the forge-npm passthrough on a Forgejo host.
func forgeNPM(svc Service, h Hosts) bool {
	return svc.Secret == "" && h.APIPrefix != "" && svc.Host == h.Git && len(svc.Paths) == 1 && svc.Paths[0] == ForgeNPMPath
}

func checkSpec(s Spec, h Hosts) error {
	if !vaultNameRe.MatchString(s.Name) || reservedPrefix(s.Name) {
		return fmt.Errorf("vault name %q is not a definition vault slug", s.Name)
	}
	repos := map[string]bool{}
	for _, svc := range s.Services {
		if svc.Secret == "" {
			if forgeNPM(svc, h) {
				continue
			}
			if !slices.Contains(EgressHosts, svc.Host) || len(svc.Paths) > 0 {
				return fmt.Errorf("vault %s: host %q needs a secret (not an egress host)", s.Name, svc.Host)
			}
			continue
		}
		if !keyRe.MatchString(svc.Secret) || strings.HasPrefix(svc.Secret, "AGENT_VAULT_") || strings.HasPrefix(svc.Secret, "FLEET_VAULT_") || strings.HasPrefix(svc.Secret, "GITHUB_APP_") || strings.HasPrefix(svc.Secret, "FORGEJO_") {
			return fmt.Errorf("vault %s: secret %q is not a definition credential key", s.Name, svc.Secret)
		}
		switch svc.Host {
		case "api.anthropic.com":
			if len(svc.Paths) > 0 {
				return fmt.Errorf("vault %s: api.anthropic.com takes no paths", s.Name)
			}
			if strings.HasPrefix(svc.Secret, "GH_") {
				return fmt.Errorf("vault %s: api.anthropic.com cannot take a GitHub key (%s)", s.Name, svc.Secret)
			}
			continue
		case h.Git, h.API:
		default:
			return fmt.Errorf("vault %s: host %q is not allowed", s.Name, svc.Host)
		}
		if svc.Secret != GitHubKey(s.Name) {
			return fmt.Errorf("vault %s: %s takes secret %s only, not %s", s.Name, svc.Host, GitHubKey(s.Name), svc.Secret)
		}
		if len(svc.Paths) == 0 {
			return fmt.Errorf("vault %s: %s needs a path", s.Name, svc.Host)
		}
		for _, p := range svc.Paths {
			owner, repo, _, ok := h.repoOf(svc.Host, p)
			if !ok {
				return fmt.Errorf("vault %s: path %q on %s is not an exact repo glob", s.Name, p, svc.Host)
			}
			repos[owner+"/"+repo] = true
		}
	}
	if len(repos) > 1 {
		return fmt.Errorf("vault %s: GitHub paths name %d repos, want one <owner>/<repo>", s.Name, len(repos))
	}
	return nil
}

// forgejoMeta are the API paths a Forgejo definition vault adds for tea. The vault matches by path prefix with
// no method filter, so /user also covers POST /user/* with the write token: repo creation is closed by the bot's
// max_repo_creation=0, the rest is bounded by the token's scope.
var forgejoMeta = []string{"/version", "/user", "/settings/api"}

// render turns a spec into the vault's services and the credential keys they
// use. The username key is the provisioner's own. Every host is pinned to
// :443: a service without a port matches any port, and the vault's plain
// http:// forward path injects too, so http://github.com/... would carry the
// PAT in cleartext (docs/adr/0065 accepted risks).
func render(s Spec, h Hosts) []service {
	var out []service
	meta := false
	for i, svc := range s.Services {
		if svc.Secret == "" {
			// No credential: the vault matches the host and lets the request through as it is.
			out = append(out, service{Name: fmt.Sprintf("egress-%d", i), Host: svc.Host + ":443" + strings.Join(svc.Paths, ""), Auth: auth{Type: "passthrough"}})
			continue
		}
		if svc.Host == "api.anthropic.com" {
			out = append(out, service{Name: "anthropic", Host: svc.Host + ":443", Auth: auth{Type: "bearer", Token: svc.Secret}})
			continue
		}
		for i, p := range svc.Paths {
			if _, _, api, _ := h.repoOf(svc.Host, p); api {
				// GitHub's API takes a Bearer token; Forgejo's takes Basic
				// x-access-token:<token>, as the owner vault does.
				a := auth{Type: "bearer", Token: svc.Secret}
				if h.APIPrefix != "" {
					a = gitAuth(svc.Secret)
				}
				out = append(out, service{Name: fmt.Sprintf("github-api-%d", i), Host: svc.Host + ":443" + p, Auth: a})
				if h.APIPrefix != "" && !meta {
					meta = true
					// tea and git probe these paths first; the repo glob
					// alone refuses them. See forgejoMeta for the reach.
					for j, m := range forgejoMeta {
						out = append(out, service{Name: fmt.Sprintf("github-api-meta-%d", j), Host: svc.Host + ":443" + h.APIPrefix + m, Auth: gitAuth(svc.Secret)})
					}
				}
			} else {
				out = append(out, service{Name: fmt.Sprintf("github-%d", i), Host: svc.Host + ":443" + p, Auth: gitAuth(svc.Secret)})
			}
		}
	}
	return out
}

func (a auth) keys() []string {
	var out []string
	for _, k := range []string{a.Token, a.Username, a.Password} {
		if k != "" {
			out = append(out, k)
		}
	}
	return out
}

// readSecret returns a credential value from the mounted Secret, "" if absent
// or empty. Errors name the key only.
func (c *Client) readSecret(key string) (string, error) {
	b, err := os.ReadFile(filepath.Join(c.SecretsDir, key))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read secret %s: %w", key, errors.Unwrap(err))
	}
	return strings.TrimSpace(string(b)), nil
}

// Lock takes vault name's lock and returns its unlock. Every Reconcile runs
// under it, and so does whatever must not interleave with a widening: a warm
// holds it across reconcile, mint and Job create, a widening across revoke-all,
// PUT and ending the definition's pods (docs/adr/0065 §3). Not re-entrant.
func (c *Client) Lock(name string) (unlock func()) {
	c.mu.Lock()
	l, ok := c.locks[name]
	if !ok {
		l = &sync.Mutex{}
		c.locks[name] = l
	}
	c.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// Reconcile makes vault s.Name match s: services (a PUT replaces the set, so
// a service removed from git is removed), credentials, and
// unmatched_host_policy=deny. A service whose secret is missing is dropped
// (fail closed) and the call errors naming the key. Unchanged inputs cost
// three GETs and no write (checked against a real v0.40.0:
// vault_live_test.go). A credential is rewritten when its Infisical value
// changes or after a provisioner restart (the memo is in-process); a value
// changed in the vault itself is not detected until then. A WIDENED service
// set first revokes every session on the vault, so a pod minted under the
// narrower spec (an older pin) loses access instead of gaining it
// (docs/adr/0065 §3); widened reports it, so the caller ends those pods.
// Widened compares (host, auth) pairs, not service names: render names by
// position, so dropping or reordering a path is a narrowing. A ReadOnly flip
// either way counts as a widening too, revoked before the new key is written.
// The caller holds Lock(s.Name).
func (c *Client) Reconcile(ctx context.Context, s Spec) (widened bool, err error) {
	if err := checkSpec(s, c.Hosts); err != nil {
		return false, err
	}
	err = c.reconcile(ctx, s, &widened)
	return widened, err
}

func (c *Client) reconcile(ctx context.Context, s Spec, widened *bool) error {
	values := map[string]string{gitUsernameKey: "x-access-token"}
	// Every value is gathered before the first write. A forge error with no
	// mounted file to fall back on returns here, so it can never narrow the
	// services the way a missing key does (docs/adr/0075 §5).
	if s.ReadOnly {
		// Only a mint is read-only: every other source of the GitHub key is
		// the mounted file, a writable PAT. A spec naming no forge repo holds
		// no forge key at all (a first responder: model credential only), so
		// there is nothing to make read-only.
		if _, _, ok := specRepo(s, c.Hosts); ok && c.Forge == nil {
			return fmt.Errorf("vault %s: read-only needs a GitHub App to mint the forge key", s.Name)
		}
	}
	if c.Forge != nil {
		if owner, repo, ok := specRepo(s, c.Hosts); ok {
			v, err := c.Forge.Token(ctx, owner, repo, s.ReadOnly)
			if err != nil && s.ReadOnly {
				// The mounted file is a writable PAT: never a read-only key.
				return fmt.Errorf("vault %s: mint read-only %s/%s: %w", s.Name, owner, repo, err)
			}
			if err != nil && c.Hosts != GitHub {
				// The mounted GH_ file is a GitHub PAT, and a Forgejo refusal
				// (no collaborator, owner not allowlisted) is final.
				return fmt.Errorf("vault %s: forge token %s/%s: %w", s.Name, owner, repo, err)
			}
			if err != nil {
				file, ferr := c.readSecret(GitHubKey(s.Name))
				if ferr != nil || file == "" {
					return fmt.Errorf("vault %s: mint %s/%s: %w", s.Name, owner, repo, err)
				}
				slog.Warn("vault: mint failed, using the mounted file", "vault", s.Name, "error", err)
				v = file
			}
			values[GitHubKey(s.Name)] = v
		}
	}
	var missing []string
	var desired []service
	for _, svc := range render(s, c.Hosts) {
		ok := true
		for _, k := range svc.Auth.keys() {
			if _, seen := values[k]; seen {
				continue
			}
			v, err := c.readSecret(k)
			if err != nil {
				return fmt.Errorf("vault %s: %w", s.Name, err)
			}
			if referenceRe.MatchString(v) {
				return fmt.Errorf("vault %s: secret %s holds an unexpanded Infisical reference", s.Name, k)
			}
			if v == "" {
				ok = false
				if !slices.Contains(missing, k) {
					missing = append(missing, k)
				}
				continue
			}
			values[k] = v
		}
		if ok {
			desired = append(desired, svc)
		}
	}
	if err := c.apply(ctx, s.Name, desired, values, "deny", s.ReadOnly, widened); err != nil {
		return err
	}
	return missingErr(s.Name, missing)
}

// ReconcileOwner makes owner's vault (readOnly: its read twin) serve repo pods (docs/adr/0075 §7): all
// of github.com:443 and api.github.com:443 carry ghToken, the owner's
// installation-wide token (on Forgejo, only the owner's paths of its one
// host: the token is ukubi-fleet's), api.anthropic.com:443 the model token, and every
// other host passes through. Any value missing is an error before the first
// write: a narrowed owner vault would widen back on the next call and revoke
// every repo pod's token. The caller holds the lock of the vault it names
// (lockVault on OwnerVault(owner), or OwnerReadVault(owner) when readOnly).
func (c *Client) ReconcileOwner(ctx context.Context, owner, ghToken string, readOnly bool) (widened bool, err error) {
	name := OwnerVault(owner)
	if readOnly {
		name = OwnerReadVault(owner)
	}
	if !vaultNameRe.MatchString(name) {
		return false, fmt.Errorf("owner %q does not make a vault name", owner)
	}
	gh := GitHubKey(name)
	// No App token (none mounted, or the mint failed): the mounted file, as a
	// definition vault does. The offline local stack provides one
	// (docs/adr/0080 §1); production has none, so the warm fails closed.
	if ghToken == "" && readOnly {
		// The mounted file is a writable PAT: never a read-only key.
		return false, fmt.Errorf("vault %s: no read-only forge token", name)
	}
	if ghToken == "" && c.Hosts != GitHub {
		return false, fmt.Errorf("vault %s: no forge token (the mounted %s is a GitHub PAT)", name, gh)
	}
	if ghToken == "" {
		file, ferr := c.readSecret(gh)
		if ferr != nil || file == "" || referenceRe.MatchString(file) {
			return false, fmt.Errorf("vault %s: no GitHub token", name)
		}
		ghToken = file
	}
	oauth, err := c.readSecret(oauthKey)
	if err != nil {
		return false, fmt.Errorf("vault %s: %w", name, err)
	}
	if oauth == "" || referenceRe.MatchString(oauth) {
		return false, missingErr(name, []string{oauthKey})
	}
	desired := []service{{Name: "anthropic", Host: "api.anthropic.com:443", Auth: auth{Type: "bearer", Token: oauthKey}}}
	values := map[string]string{oauthKey: oauth}
	if !readOnly {
		// Required, like the model token: an optional key that vanishes and
		// returns would narrow then widen the vault and end every session twice.
		realm, rerr := c.readSecret(realmKey)
		if rerr != nil {
			return false, fmt.Errorf("vault %s: %w", name, rerr)
		}
		if realm == "" || referenceRe.MatchString(realm) {
			return false, missingErr(name, []string{realmKey})
		}
		desired = append(desired, service{Name: "realm", Host: RealmHost + ":443/mcp", Auth: auth{Type: "bearer", Token: realmKey}})
		values[realmKey] = realm
	}
	if h := c.Hosts; h == GitHub {
		// The whole of both hosts: the token is the owner's installation's.
		desired = append(desired,
			service{Name: "github", Host: h.Git + ":443", Auth: gitAuth(gh)},
			service{Name: "github-api", Host: h.API + ":443", Auth: auth{Type: "bearer", Token: gh}})
	} else {
		// Forgejo's token is ukubi-fleet's, identity-wide: only this owner's
		// git and API paths carry it (Basic on both), as written and
		// lowercased (git matches paths case-sensitively); the rest of the
		// host passes through bare. An owner "api" would cover every repo's
		// API.
		if !ownerSegRe.MatchString(owner) || strings.EqualFold(owner, strings.Split(h.APIPrefix, "/")[1]) {
			return false, fmt.Errorf("vault %s: owner %q is no forge path segment", name, owner)
		}
		for i, o := range slices.Compact([]string{owner, strings.ToLower(owner)}) {
			desired = append(desired,
				service{Name: fmt.Sprintf("forge-%d", i), Host: h.Git + ":443/" + o + "/*", Auth: gitAuth(gh)},
				service{Name: fmt.Sprintf("forge-api-%d", i), Host: h.API + ":443" + h.APIPrefix + "/repos/" + o + "/*", Auth: gitAuth(gh)})
		}
	}
	values[gitUsernameKey], values[gh] = "x-access-token", ghToken
	err = c.apply(ctx, name, desired, values, "passthrough", readOnly, &widened)
	return widened, err
}

// apply writes one vault: created if absent (its policy set at once: a new
// vault starts in passthrough), credentials, services, policy, then stale
// keys. values holds every key desired names. readOnly keeps readOnlyKey.
func (c *Client) apply(ctx context.Context, name string, desired []service, values map[string]string, policy string, readOnly bool, widened *bool) error {
	want := map[string]string{}
	for _, svc := range desired {
		for _, k := range svc.Auth.keys() {
			want[k] = values[k]
		}
	}
	if readOnly {
		want[readOnlyKey] = "true"
	}
	sort.Slice(desired, func(i, j int) bool { return desired[i].Name < desired[j].Name })

	var current struct {
		Services []service `json:"services"`
	}
	err := c.do(ctx, http.MethodGet, "/v1/vaults/"+name+"/services", nil, &current)
	existed := err == nil
	switch {
	case isStatus(err, http.StatusNotFound) && len(desired) == 0:
		return nil
	case isStatus(err, http.StatusNotFound):
		if err := c.do(ctx, http.MethodPost, "/v1/vaults", map[string]string{"name": name}, nil); err != nil && !isStatus(err, http.StatusConflict) {
			return fmt.Errorf("vault %s: create: %w", name, err)
		}
		if err := c.do(ctx, http.MethodPatch, "/v1/vaults/"+name+"/settings", map[string]string{"unmatched_host_policy": policy}, nil); err != nil {
			return fmt.Errorf("vault %s: %s policy: %w", name, policy, err)
		}
	case err != nil:
		return fmt.Errorf("vault %s: services: %w", name, err)
	}

	var listed struct {
		Keys []string `json:"keys"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/credentials?vault="+url.QueryEscape(name), nil, &listed); err != nil {
		return fmt.Errorf("vault %s: credentials: %w", name, err)
	}
	// A read_only flip: the key about to be written has other permissions than
	// the one live sessions were pinned to. A new vault has no sessions.
	if existed && slices.Contains(listed.Keys, readOnlyKey) != readOnly {
		if _, err := c.revokeWhere(ctx, name, func(string) bool { return true }); err != nil {
			return fmt.Errorf("vault %s: read_only changed, so revoking its sessions first: %w", name, err)
		}
		*widened = true
	}
	c.mu.Lock()
	memo := c.set[name]
	if memo == nil {
		memo = map[string][32]byte{}
		c.set[name] = memo
	}
	changed := map[string]string{}
	for k, v := range want {
		if sum := sha256.Sum256([]byte(v)); !slices.Contains(listed.Keys, k) || memo[k] != sum {
			changed[k] = v
		}
	}
	c.mu.Unlock()
	if len(changed) > 0 {
		if err := c.do(ctx, http.MethodPost, "/v1/credentials", map[string]any{"vault": name, "credentials": changed}, nil); err != nil {
			// The request carried values: the vault's own text is not
			// forwarded, in case it ever echoes one.
			return fmt.Errorf("vault %s: set credentials: %w", name, statusOnly(err))
		}
		c.mu.Lock()
		for k, v := range changed {
			memo[k] = sha256.Sum256([]byte(v))
		}
		c.mu.Unlock()
		slog.Info("vault: credentials set", "vault", name, "keys", sortedKeys(changed))
	}

	sort.Slice(current.Services, func(i, j int) bool { return current.Services[i].Name < current.Services[j].Name })
	if !slices.Equal(current.Services, desired) {
		if slices.ContainsFunc(desired, func(d service) bool {
			return !slices.ContainsFunc(current.Services, func(c service) bool { return c.Host == d.Host && c.Auth == d.Auth })
		}) && !*widened {
			if _, err := c.revokeWhere(ctx, name, func(string) bool { return true }); err != nil {
				return fmt.Errorf("vault %s: widening, so revoking its sessions first: %w", name, err)
			}
			*widened = true
		}
		if desired == nil {
			desired = []service{}
		}
		if err := c.do(ctx, http.MethodPut, "/v1/vaults/"+name+"/services", map[string]any{"services": desired}, nil); err != nil {
			return fmt.Errorf("vault %s: set services: %w", name, err)
		}
		slog.Info("vault: services set", "vault", name, "count", len(desired))
	}

	var settings struct {
		Policy string `json:"unmatched_host_policy"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/vaults/"+name+"/settings", nil, &settings); err != nil {
		return fmt.Errorf("vault %s: settings: %w", name, err)
	}
	if settings.Policy != policy {
		if err := c.do(ctx, http.MethodPatch, "/v1/vaults/"+name+"/settings", map[string]string{"unmatched_host_policy": policy}, nil); err != nil {
			return fmt.Errorf("vault %s: %s policy: %w", name, policy, err)
		}
	}

	// After the PUT, so no service still names a deleted key.
	var stale []string
	for _, k := range listed.Keys {
		if _, ok := want[k]; !ok {
			stale = append(stale, k)
		}
	}
	if len(stale) > 0 {
		if err := c.do(ctx, http.MethodDelete, "/v1/credentials", map[string]any{"vault": name, "keys": stale}, nil); err != nil {
			return fmt.Errorf("vault %s: delete credentials: %w", name, err)
		}
		c.mu.Lock()
		for _, k := range stale {
			delete(memo, k)
		}
		c.mu.Unlock()
		slog.Info("vault: credentials removed", "vault", name, "keys", stale)
	}
	return nil
}

// specRepo is the one <owner>/<repo> a checked spec's forge paths name.
func specRepo(s Spec, h Hosts) (owner, repo string, ok bool) {
	for _, svc := range s.Services {
		if len(svc.Paths) == 0 || (svc.Host != h.Git && svc.Host != h.API) {
			continue
		}
		owner, repo, _, ok := h.repoOf(svc.Host, svc.Paths[0])
		return owner, repo, ok
	}
	return "", "", false
}

func missingErr(vault string, missing []string) error {
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("vault %s: secret %s not set in Infisical agent-vault /agent-vault", vault, strings.Join(missing, ", "))
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (c *Client) vaultNames(ctx context.Context) ([]string, error) {
	var list struct {
		Vaults []struct {
			Name string `json:"name"`
		} `json:"vaults"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/vaults", nil, &list); err != nil {
		return nil, fmt.Errorf("list vaults: %w", err)
	}
	out := make([]string, 0, len(list.Vaults))
	for _, v := range list.Vaults {
		out = append(out, v.Name)
	}
	return out, nil
}

// Prune empties every vault this agent administers that is not in keep and
// not "executor-"-prefixed (reserved for the bridge executor, ADR 0072) or
// OwnerPrefix-prefixed (repo pods, reconciled by ReconcileOwner). The
// vault itself stays: harmless, and cheap to re-fill. Only for the FULL set.
func (c *Client) Prune(ctx context.Context, keep map[string]bool) error {
	names, err := c.vaultNames(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, n := range names {
		if keep[n] || reservedPrefix(n) || !vaultNameRe.MatchString(n) {
			continue
		}
		unlock := c.Lock(n)
		_, err := c.Reconcile(ctx, Spec{Name: n}) // an empty set never widens
		unlock()
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Mint issues a proxy-role session token on vault, labelled label, for at
// least MinTTL. Generic: the bridge executor reuses it.
func (c *Client) Mint(ctx context.Context, vault, label string, ttl time.Duration) (string, error) {
	ttl = max(ttl, MinTTL)
	var out struct {
		Token string `json:"token"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/sessions", map[string]any{"vault": vault, "ttl_seconds": int(ttl.Seconds()), "label": label}, &out); err != nil {
		return "", fmt.Errorf("vault %s: mint: %w", vault, err)
	}
	if out.Token == "" {
		return "", fmt.Errorf("vault %s: mint returned no token", vault)
	}
	return out.Token, nil
}

// Revoke deletes the sessions on vault labelled exactly label (the mint
// response has no id, so: list, then delete). A missing vault is nothing to
// revoke. Own budget, off the caller's cancellation. Generic: the bridge
// executor reuses it.
func (c *Client) Revoke(ctx context.Context, vault, label string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeBudget)
	defer cancel()
	n, err := c.revokeWhere(ctx, vault, func(l string) bool { return l == label })
	if err == nil {
		slog.Info("vault: revoked", "vault", vault, "label", label, "revoked", n)
	}
	return err
}

// revokeWhere returns how many sessions it deleted.
func (c *Client) revokeWhere(ctx context.Context, vault string, match func(label string) bool) (int, error) {
	var list struct {
		Sessions []struct {
			ID    string `json:"id"`
			Label string `json:"label"`
		} `json:"sessions"`
	}
	q := "?vault=" + url.QueryEscape(vault)
	err := c.do(ctx, http.MethodGet, "/v1/sessions"+q, nil, &list)
	if isStatus(err, http.StatusNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("vault %s: list sessions: %w", vault, err)
	}
	var errs []error
	n := 0
	for _, s := range list.Sessions {
		if !match(s.Label) {
			continue
		}
		if err := c.do(ctx, http.MethodDelete, "/v1/sessions/"+url.PathEscape(s.ID)+q, nil, nil); err != nil && !isStatus(err, http.StatusNotFound) {
			errs = append(errs, fmt.Errorf("vault %s: revoke %s: %w", vault, s.Label, err))
		} else {
			n++
		}
	}
	return n, errors.Join(errs...)
}

// CA is the vault's MITM root certificate (public).
func (c *Client) CA(ctx context.Context) ([]byte, error) {
	var buf bytes.Buffer
	if err := c.do(ctx, http.MethodGet, "/v1/mitm/ca.pem", nil, &buf); err != nil {
		return nil, fmt.Errorf("vault CA: %w", err)
	}
	return buf.Bytes(), nil
}

// ProxyURL is a session pod's HTTPS_PROXY.
func (c *Client) ProxyURL(token, vault string) string {
	return "http://" + url.UserPassword(token, vault).String() + "@" + c.Proxy
}

type statusError struct {
	Status int
	Msg    string
}

func (e *statusError) Error() string { return strings.TrimSpace(fmt.Sprintf("%d %s", e.Status, e.Msg)) }

// statusOnly drops the vault's own error text, keeping the status.
func statusOnly(err error) error {
	var se *statusError
	if errors.As(err, &se) {
		return &statusError{Status: se.Status}
	}
	return err
}

func isStatus(err error, code int) bool {
	var se *statusError
	return errors.As(err, &se) && se.Status == code
}

// do sends one API call with the agent token, read per call (kubelet
// refreshes the mounted Secret, so a rotation needs no restart). out is JSON,
// or raw bytes into a *bytes.Buffer. Errors carry the status and the vault's
// own `error` text, never a request body.
func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	token, err := c.readSecret(TokenKey)
	if err != nil {
		return err
	}
	if token == "" {
		return errors.New("vault: " + TokenKey + " is not set (run gitops/scripts/agent-vault-bootstrap.sh in infra-bootstrap)")
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.API+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		return &statusError{Status: resp.StatusCode, Msg: e.Error}
	}
	switch o := out.(type) {
	case nil:
		return nil
	case *bytes.Buffer:
		o.Write(b)
		return nil
	default:
		return json.Unmarshal(b, out)
	}
}
