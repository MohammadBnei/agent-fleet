// Package grpcserver implements ProvisionerService — renamed and grown
// from E2eProvisionerService (docs/adr/0019/0020). The provisioner holds no
// Postgres credentials at all: every method here treats Kubernetes itself
// as the durable source of truth for session/pod state (pod existence and
// phase), never a database row. core is the only caller (docs/adr/0020's
// hub-and-spoke rule) — no worker pod or sidecar ever reaches this service
// directly, including for e2e requests.
package grpcserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/wait"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"

	"github.com/MohammadBnei/agent-fleet/provisioner/internal/catalog"
	"github.com/MohammadBnei/agent-fleet/provisioner/internal/forge"
	"github.com/MohammadBnei/agent-fleet/provisioner/internal/git"
	"github.com/MohammadBnei/agent-fleet/provisioner/internal/k8s"
	"github.com/MohammadBnei/agent-fleet/provisioner/internal/spans"
	"github.com/MohammadBnei/agent-fleet/provisioner/internal/vault"
)

// EventReporter is the narrow slice of coreclient.Client this server
// needs — a hand-written fake satisfies it in tests, no live gRPC
// connection to core required.
type EventReporter interface {
	ReportEvent(ctx context.Context, event *agentfleetv1.PodEvent)
}

type Server struct {
	agentfleetv1.UnimplementedProvisionerServiceServer
	k8sc    *k8s.Client
	git     *git.Manager
	core    EventReporter
	e2eHost string
	// FleetShared* configure git.Manager.SyncFleetShared's source (docs/adr/
	// 0031) — empty FleetSharedRepoURL disables the sync entirely (used by
	// tests that don't care about fleet-shared content).
	fleetSharedRepoURL string
	fleetSharedBranch  string
	// version is the release this provisioner runs as, FLEET_VERSION (see
	// config.Config.Version). Reported by GetVersion, and the default ref
	// ListDefinitionFiles reads definitions at.
	version string
	// definitionsRef is FLEET_DEFINITIONS_REF: overrides version as the ref
	// definitions are read at (kind and dev point it at a branch).
	definitionsRef string
	// vault is the Agent Vault client (docs/adr/0065); it fails closed on its
	// own without an agent token.
	vault *vault.Client
	// gh is the forge (FORGE): the repos sync source (docs/adr/0074, amended
	// by 0075) and the repo pods' owner tokens (0075 §7).
	gh forge.Forge
	// forgeHost is FORGE_URL's host: the only host a repo pod's URL may name.
	forgeHost string
	// gitName/gitEmail author a repo session's commits (docs/adr/0075 §8).
	gitName, gitEmail string
	// specs is core's last full vault set, kept so RefreshVaults can push
	// re-minted tokens while core is down (docs/adr/0075 §5).
	specsMu sync.Mutex
	specs   []*agentfleetv1.VaultSpec
}

// SetForge wires the forge (docs/adr/0074, 0075) and its host (FORGE_URL's).
// Unset, ListGitHubRepos and every repo warm fail closed.
func (s *Server) SetForge(f forge.Forge, host string) { s.gh, s.forgeHost = f, host }

// SetGitIdentity sets the author of repo sessions' commits (docs/adr/0075 §8).
func (s *Server) SetGitIdentity(name, email string) { s.gitName, s.gitEmail = name, email }

// SetDefinitionsRef sets FLEET_DEFINITIONS_REF (docs/adr/0062). A setter
// rather than an eighth positional string on New, which already takes six.
func (s *Server) SetDefinitionsRef(ref string) { s.definitionsRef = ref }

// claudeHomeDir is no longer a parameter: fleet-shared is seeded into each
// session's OWN claude-home (git.Manager.ClaudeHomePath), not into one shared
// directory every pod mounted, so there is no single path left to configure.
func New(k8sc *k8s.Client, gitMgr *git.Manager, core EventReporter, vc *vault.Client, e2eHost string, fleetSharedRepoURL, fleetSharedBranch, version string) *Server {
	return &Server{
		k8sc: k8sc, git: gitMgr, core: core, vault: vc, e2eHost: e2eHost,
		fleetSharedRepoURL: fleetSharedRepoURL, fleetSharedBranch: fleetSharedBranch,
		version: version, forgeHost: vault.GitHub.Git,
	}
}

// --- what replaced the sandbox (docs/adr/0048 §6) ---

// ExposeSession publishes a port from a session's pod at a public URL.
//
// Idempotent, and that is a requirement rather than a nicety: the agent is
// told it may call expose() again after a warm, and a session's pod changes
// identity on every warm while its hostname must not.
func (s *Server) ExposeSession(ctx context.Context, req *agentfleetv1.ExposeSessionRequest) (*agentfleetv1.ExposeSessionResponse, error) {
	url, err := s.k8sc.ExposeSession(ctx, req.GetSessionId(), req.GetPort(), s.e2eHost)
	if err != nil {
		return nil, fmt.Errorf("expose session: %w", err)
	}
	slog.Info("grpcserver ExposeSession", "sessionId", req.GetSessionId(), "port", req.GetPort(), "url", url)
	return &agentfleetv1.ExposeSessionResponse{Url: url}, nil
}

func (s *Server) UnexposeSession(ctx context.Context, req *agentfleetv1.UnexposeSessionRequest) (*agentfleetv1.UnexposeSessionResponse, error) {
	if err := s.k8sc.UnexposeSession(ctx, req.GetSessionId()); err != nil {
		return nil, fmt.Errorf("unexpose session: %w", err)
	}
	slog.Info("grpcserver UnexposeSession", "sessionId", req.GetSessionId())
	return &agentfleetv1.UnexposeSessionResponse{}, nil
}

// ProvisionService is what is left of the ingredient system: a shared
// Postgres or Redis, keyed by repo, minted on demand.
//
// Reuses MintServiceCredentials rather than growing a parallel path — the
// scope rules (ADR-0034) are unchanged and were never the part that was
// wrong. What changed is who decides a service is needed: the agent asks for
// one when it turns out to need it, instead of a profile table declaring it
// up front for every session on the repo.
func (s *Server) ProvisionService(ctx context.Context, req *agentfleetv1.ProvisionServiceRequest) (*agentfleetv1.ProvisionServiceResponse, error) {
	if _, ok := catalog.Services[req.GetKind()]; !ok {
		return nil, fmt.Errorf("unknown service %q", req.GetKind())
	}
	dsn, err := s.k8sc.MintServiceCredentials(ctx, req.GetRepo(), req.GetSessionId(), req.GetKind(), k8s.ScopeModeTaskScoped)
	if err != nil {
		return nil, fmt.Errorf("mint %s credentials: %w", req.GetKind(), err)
	}
	slog.Info("grpcserver ProvisionService", "sessionId", req.GetSessionId(), "repo", req.GetRepo(), "kind", req.GetKind())
	return &agentfleetv1.ProvisionServiceResponse{Dsn: dsn}, nil
}

// SyncRepoCache refreshes one repo's clone cache without creating a pod.
//
// Until this existed, CreateWorkerPod was the only thing that ever advanced
// the cache, so a repo added to the `repos` table stayed uncloned until its
// first session paid for a cold clone, and an idle repo's cache went stale
// with nothing able to touch it.
//
// repo_url is trusted here because core resolved it from the `repos` table —
// the same rule ProvisionService follows for repo. The provisioner has no
// database to check it against.
func (s *Server) SyncRepoCache(ctx context.Context, req *agentfleetv1.SyncRepoCacheRequest) (*agentfleetv1.SyncRepoCacheResponse, error) {
	// repo is joined into a filesystem path (git.Manager.repoPath), so an
	// empty one would name the whole cache directory rather than a repo.
	if req.GetRepo() == "" || req.GetRepoUrl() == "" {
		return nil, status.Error(codes.InvalidArgument, "repo and repo_url are required")
	}
	started := time.Now()
	res, err := s.git.EnsureRepoCloned(ctx, req.GetRepo(), req.GetRepoUrl())
	if err != nil {
		// Returned verbatim: git.Manager.run already put git's own stderr in
		// here, and that line is the entire diagnostic the operator gets.
		return nil, fmt.Errorf("sync repo cache %q: %w", req.GetRepo(), err)
	}
	slog.Info("grpcserver SyncRepoCache", "repo", req.GetRepo(), "cloned", res.Cloned, "advanced", res.Advanced, "head", res.Head)
	return &agentfleetv1.SyncRepoCacheResponse{
		Cloned:          res.Cloned,
		Head:            res.Head,
		CommitsAdvanced: int32(res.Advanced),
		HeadChanged:     res.Changed,
		DurationMs:      time.Since(started).Milliseconds(),
	}, nil
}

// SweepSession reclaims a session's disk — both halves, which live on
// different volumes: the working-tree PVC and the SDK state directory.
//
// Both deletes are attempted even if the first fails, and the error is
// reported afterwards. Returning early would leave core unable to mark the
// session swept, so the next GC pass would retry the half that already
// succeeded — harmless, but it would also never make progress on the other.
func (s *Server) SweepSession(ctx context.Context, req *agentfleetv1.SweepSessionRequest) (*agentfleetv1.SweepSessionResponse, error) {
	pvcErr := s.k8sc.DeleteSessionPVC(ctx, req.GetSessionId())
	dirErr := s.git.DeleteSessionDir(req.GetSessionId())
	if pvcErr != nil {
		return nil, fmt.Errorf("sweep session pvc: %w", pvcErr)
	}
	if dirErr != nil {
		return nil, fmt.Errorf("sweep session dir: %w", dirErr)
	}
	slog.Info("grpcserver SweepSession", "sessionId", req.GetSessionId())
	return &agentfleetv1.SweepSessionResponse{}, nil
}

// --- worker pods (new, docs/adr/0019/0020) ---

// sessionIDRe: core mints UUIDs; tests use short names like task-1.
var sessionIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*$`)

func (s *Server) CreateWorkerPod(ctx context.Context, req *agentfleetv1.CreateWorkerPodRequest) (*agentfleetv1.CreateWorkerPodResponse, error) {
	// docs/adr/0063: the session id names claude-home/<id> and its sibling
	// <id>-genome, so it may not climb out or look like a genome itself.
	if !sessionIDRe.MatchString(req.GetSessionId()) || strings.Contains(req.GetSessionId(), "-genome") {
		return nil, status.Error(codes.InvalidArgument, "invalid session id")
	}
	// Every step below is a warm.* child span (and a line of the timings log),
	// so a slow warm shows where it went, in Tempo and without it.
	ctx = spans.WithRecorder(ctx)
	defer func() {
		slog.Info("grpcserver CreateWorkerPod timings", "sessionId", req.GetSessionId(), "repo", req.GetRepo(), "steps", spans.Summary(ctx))
	}()
	sessAttr, repoAttr := attribute.String("session_id", req.GetSessionId()), attribute.String("repo", req.GetRepo())
	genome := make([]git.GenomeFile, 0, len(req.GetGenome()))
	for _, f := range req.GetGenome() {
		genome = append(genome, git.GenomeFile{Path: f.GetPath(), Body: f.GetBody()})
	}
	if err := git.CheckGenome(genome); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	// docs/adr/0064: a profile switches the pod to the definition profile.
	// Checked before anything is reported or touched.
	var definition *k8s.DefinitionProfile
	var memory *k8s.MemoryProfile
	if d := req.GetDefinition(); d != nil {
		if d.GetName() == "" || d.GetGitAuthorName() == "" || d.GetGitAuthorEmail() == "" {
			return nil, status.Error(codes.InvalidArgument, "definition profile needs a name and a git identity")
		}
		if len(req.GetToolKeys()) > 0 {
			return nil, status.Error(codes.InvalidArgument, "a definition session never gets tool keys")
		}
		// The definition's worker-side hardening (FLEET_DEFINITION) needs this
		// release's worker, so only the provisioner's default image runs one.
		if req.GetImage() != "" {
			return nil, status.Error(codes.InvalidArgument, "a definition session runs the default worker image only")
		}
		// docs/adr/0065: an older core sends no vault, and its warm fails here.
		// timeout_seconds is no longer read: limits.timeout is core's idle
		// timeout, and the pod's lifetime is podLifetime.
		if d.GetVault() == nil || d.GetVault().GetName() != d.GetName() {
			return nil, status.Error(codes.InvalidArgument, "definition profile needs its own vault (docs/adr/0065)")
		}
		if d.GetGuaranteed() {
			if err := k8s.ValidateGuaranteed(d.GetCpu(), d.GetMemory()); err != nil {
				return nil, status.Error(codes.InvalidArgument, err.Error())
			}
		}
		definition = &k8s.DefinitionProfile{Name: d.GetName(), GitAuthorName: d.GetGitAuthorName(), GitAuthorEmail: d.GetGitAuthorEmail(), CPU: d.GetCpu(), Memory: d.GetMemory(), Guaranteed: d.GetGuaranteed(), ClusterRead: d.GetClusterRead(), ClusterLogNamespaces: d.GetClusterLogNamespaces(), TrustSet: d.GetTrustSet()}
		// docs/adr/0086 §5: a long-lived agent's pod gets its memory repos by the session's stored set. A bad or
		// missing set refuses the pod in applyMemory.
		if d.GetStanding() {
			memory = &k8s.MemoryProfile{Agent: d.GetName(), Set: d.GetTrustSet()}
		}
	}
	// docs/adr/0091 step 6b: a role pod with a character gets that character's memory by the session's stored set.
	// Checked here so a bad name or set refuses before a token is minted.
	if req.GetRole() != "" && req.GetCharacter() != "" && definition == nil {
		if len(req.GetToolKeys()) > 0 {
			return nil, status.Error(codes.InvalidArgument, "a character pod never gets tool keys")
		}
		memory = &k8s.MemoryProfile{Agent: req.GetCharacter(), Set: req.GetTrustSet()}
		if err := memory.Validate(); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
	}
	// docs/adr/0075 §7: every repo pod uses its owner's vault. Checked before
	// anything is reported or touched, like the profile above.
	var owner string
	if definition == nil {
		var err error
		if owner, err = repoOwner(req.GetRepoUrl(), s.forgeHost); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
	}
	// A live Job refuses the create before anything is reported: PROVISIONING/CREATED written for a create that then
	// refuses would put a live phase over the row of a session whose pod is the old one (or about to be gone).
	// A Job being deleted reads as live here (no finished phase). The check after the fetch stays for a Job that
	// appears meanwhile.
	if j, exists, err := s.k8sc.GetWorkerJob(ctx, req.GetSessionId()); err == nil && exists && !j.Terminal() {
		return nil, status.Error(codes.FailedPrecondition, "a worker pod is still running for this session")
	}
	// Reported immediately, before any git/k8s work starts — otherwise a
	// claimed task with a hung or merely slow provisioning step is
	// indistinguishable from one the provisioner never received at all
	// (confirmed live: a task sat claimed for 20+ minutes with zero pod
	// events either way). PROVISIONING's `message` carries the current
	// sub-step rather than a new enum value per step, since these are
	// provisioner-internal detail, not states any other component branches
	// on — see core.proto's own comment on the enum value.
	s.reportEvent(ctx, req.GetSessionId(), agentfleetv1.SessionKind_SESSION_KIND_WORKER, agentfleetv1.PodPhase_POD_PHASE_PROVISIONING, "", "cloning repo")
	// No pod's clone contacts the remote (it holds no credential): it reads
	// the cache's origin/<base>, so this fetch is load-bearing, never skipped.
	//
	// It runs alongside the claude-home steps, which touch only this
	// session's claude-home and the fleet-shared clone, never the cache.
	// Everything after the join stays after it: the terminal Job delete and
	// the genome swap must not run for a warm whose fetch fails (the failed
	// Job is the evidence; docs/adr/0063's swap waits for no live Job), and
	// minting during the fetch would hold the owner's vault lock across it,
	// queueing every warm on that owner behind this one's fetch. The fetch is
	// always joined, so no early return leaves it running. It still runs on
	// the request ctx, as it always did: core's deadline on CreateWorkerPod
	// (2 min) can kill it mid-way. A claude-home seeded for a warm whose fetch
	// then failed is not swept here: the session gets one on its next warm
	// anyway, and core's retention GC (SweepSession) removes it with the rest
	// of the session's disk.
	fetched := make(chan error, 1)
	go func() { fetched <- s.git.EnsureRepoFetched(ctx, req.GetRepo(), req.GetRepoUrl()) }() // spans itself
	homeMsg, homeErr := s.prepareClaudeHome(ctx, req.GetSessionId(), definition != nil)
	if err := <-fetched; err != nil {
		s.reportEvent(ctx, req.GetSessionId(), agentfleetv1.SessionKind_SESSION_KIND_WORKER, agentfleetv1.PodPhase_POD_PHASE_CRASHED, "", "clone/fetch failed: "+err.Error())
		return nil, fmt.Errorf("ensure repo cloned: %w", err)
	}
	// No worktree step. The session's working tree is cloned by an init
	// container in the pod itself, because it lives on a per-session
	// local-path PVC this process never mounts (docs/adr/0048 §4/§5) — a
	// worktree added here would land on a different volume, silently.
	s.reportEvent(ctx, req.GetSessionId(), agentfleetv1.SessionKind_SESSION_KIND_WORKER, agentfleetv1.PodPhase_POD_PHASE_CREATED, "", "")
	if homeErr != nil {
		s.reportEvent(ctx, req.GetSessionId(), agentfleetv1.SessionKind_SESSION_KIND_WORKER, agentfleetv1.PodPhase_POD_PHASE_CRASHED, "", homeMsg+homeErr.Error())
		return nil, homeErr
	}

	// No service ingredients to resolve up front. A session gets a Postgres
	// when it asks for one via request_service, not because a profile row
	// declared that every session on this repo might want one — which is what
	// made a shared instance the fleet's problem to mint, size and tear down
	// on behalf of sessions that often never touched it (docs/adr/0048 §6).

	// The Job name is per session, and reconcile keeps a Failed Job for its
	// TTL, so a re-warm after a crash would die on AlreadyExists.
	if err := spans.Do(ctx, "warm.replace_terminal_worker_job", func(ctx context.Context) error {
		return s.replaceTerminalWorkerJob(ctx, req.GetSessionId())
	}, sessAttr); err != nil {
		s.reportEvent(ctx, req.GetSessionId(), agentfleetv1.SessionKind_SESSION_KIND_WORKER, agentfleetv1.PodPhase_POD_PHASE_CRASHED, "", "previous pod cleanup failed: "+err.Error())
		return nil, fmt.Errorf("replace terminal worker job: %w", err)
	}
	// docs/adr/0063. After the terminal Job is gone and only with no live one:
	// the swap would otherwise pull the genome out from under a running pod.
	// Fatal: a stale genome would run the session under rules core no longer
	// renders.
	if _, exists, err := s.k8sc.GetWorkerJob(ctx, req.GetSessionId()); err != nil || exists {
		if err == nil {
			err = status.Error(codes.FailedPrecondition, "a worker pod is still running for this session")
		}
		return nil, err
	}
	if err := spans.Do(ctx, "warm.write_genome", func(context.Context) error {
		return s.git.WriteGenome(req.GetSessionId(), genome)
	}, sessAttr, attribute.Int("files", len(genome))); err != nil {
		s.reportEvent(ctx, req.GetSessionId(), agentfleetv1.SessionKind_SESSION_KIND_WORKER, agentfleetv1.PodPhase_POD_PHASE_CRASHED, "", "context packs write failed: "+err.Error())
		return nil, fmt.Errorf("write genome: %w", err)
	}

	// docs/adr/0065: the vault matches the pinned spec, the CA is published,
	// and this pod's token is minted, all before the pod exists. Any failure
	// (a missing secret, no vault, no agent token, no egress lock) refuses the
	// warm here. The vault's lock is held through the Job create, so a
	// widening runs wholly before this warm (whose reconcile then sees it) or
	// wholly after (its revoke-all and Job delete then reach this pod).
	if definition != nil {
		defer s.lockVault(ctx, definition.Name)()
		s.reportEvent(ctx, req.GetSessionId(), agentfleetv1.SessionKind_SESSION_KIND_WORKER, agentfleetv1.PodPhase_POD_PHASE_PROVISIONING, "", "minting vault token")
		mctx, end := spans.Start(ctx, "warm.mint_definition_token", sessAttr)
		token, l, deadline, err := s.mintDefinitionToken(mctx, req.GetSessionId(), req.GetDefinition())
		end(err)
		if err != nil {
			s.reportEvent(ctx, req.GetSessionId(), agentfleetv1.SessionKind_SESSION_KIND_WORKER, agentfleetv1.PodPhase_POD_PHASE_CRASHED, "", status.Convert(err).Message())
			return nil, err
		}
		definition.ProxyURL, definition.DeadlineSeconds, definition.VaultLabel = s.vault.ProxyURL(token, definition.Name), deadline, l
		// The sidecar's egress router sends exactly the vault's service hosts to it.
		for _, svc := range req.GetDefinition().GetVault().GetServices() {
			if h := svc.GetHost(); !slices.Contains(definition.VaultHosts, h) {
				definition.VaultHosts = append(definition.VaultHosts, h)
			}
		}
	}
	// docs/adr/0075 §7: the same, on the owner's vault, under its lock: a
	// widening (the owner vault's first creation) then revokes and ends only
	// pods minted before this one.
	var repoVault *k8s.RepoVault
	if definition == nil {
		readOnly := repoReadOnly(req.GetRole(), req.GetTrustSet(), req.GetRepo(), req.GetInfraReadOnly())
		name := ownerVaultFor(owner, readOnly)
		defer s.lockVault(ctx, name)()
		s.reportEvent(ctx, req.GetSessionId(), agentfleetv1.SessionKind_SESSION_KIND_WORKER, agentfleetv1.PodPhase_POD_PHASE_PROVISIONING, "", "minting vault token")
		mctx, end := spans.Start(ctx, "warm.mint_repo_token", sessAttr, attribute.String("owner", owner), attribute.Bool("read_only", readOnly))
		token, l, deadline, err := s.mintRepoToken(mctx, req.GetSessionId(), owner, readOnly)
		end(err)
		if err != nil {
			s.reportEvent(ctx, req.GetSessionId(), agentfleetv1.SessionKind_SESSION_KIND_WORKER, agentfleetv1.PodPhase_POD_PHASE_CRASHED, "", status.Convert(err).Message())
			return nil, err
		}
		repoVault = &k8s.RepoVault{
			Vault: name, ProxyURL: s.vault.ProxyURL(token, name), DeadlineSeconds: deadline, VaultLabel: l,
			GitAuthorName: s.gitName, GitAuthorEmail: s.gitEmail, ReadOnly: readOnly,
		}
	}

	s.reportEvent(ctx, req.GetSessionId(), agentfleetv1.SessionKind_SESSION_KIND_WORKER, agentfleetv1.PodPhase_POD_PHASE_PROVISIONING, "", "creating pod")
	podCtx, endPod := spans.Start(ctx, "warm.k8s_create_worker_pod", sessAttr, repoAttr)
	// docs/adr/0091 §5: a role pod gets no cluster-access shim, whatever the repo allows.
	toolKeys := req.GetToolKeys()
	if req.GetRole() != "" {
		toolKeys = nil
	}
	err := s.k8sc.CreateWorkerPod(podCtx, k8s.WorkerPodSpec{
		SessionID:     req.GetSessionId(),
		Repo:          req.GetRepo(),
		RepoURL:       req.GetRepoUrl(),
		BaseBranch:    req.GetBaseBranch(),
		LeaseID:       req.GetLeaseId(),
		ResumeID:      req.GetResumeSessionId(),
		ResumeFromSeq: req.GetResumeFromSeq(),
		ToolKeys:      toolKeys,
		Image:         req.GetImage(),
		ServiceRefs:   nil,
		ExtraEnv:      nil,
		Definition:    definition,
		RepoVault:     repoVault,
		Memory:        memory,
		// Only a definition pod reads it (k8s gatewayKey).
		SharedGatewayKey: req.GetDefinitionSharedGatewayKey(),
		Role:             req.GetRole(),
		ClusterWrite:     holdsWrite(req.GetRole(), req.GetTrustSet()),
	})
	endPod(err)
	if err != nil {
		v, label := "", ""
		if definition != nil {
			v, label = definition.Name, definition.VaultLabel
		} else {
			v, label = repoVault.Vault, repoVault.VaultLabel
		}
		if rerr := s.vault.Revoke(ctx, v, label); rerr != nil {
			slog.Warn("grpcserver CreateWorkerPod: revoking the token of a pod never created (its TTL bounds it)", "sessionId", req.GetSessionId(), "error", rerr)
		}
		s.reportEvent(ctx, req.GetSessionId(), agentfleetv1.SessionKind_SESSION_KIND_WORKER, agentfleetv1.PodPhase_POD_PHASE_CRASHED, "", "pod create failed: "+err.Error())
		return nil, fmt.Errorf("create worker pod: %w", err)
	}

	podName := k8s.WorkerResourceName(req.GetSessionId())
	s.reportEvent(ctx, req.GetSessionId(), agentfleetv1.SessionKind_SESSION_KIND_WORKER, agentfleetv1.PodPhase_POD_PHASE_SCHEDULED, podName, "")
	// Same resolution the pod spec just used, so core records the build this
	// session is actually running rather than whatever the defaults become.
	workerImage, sidecarImage := s.k8sc.ResolveImages(req.GetImage())
	slog.Info("grpcserver CreateWorkerPod", "sessionId", req.GetSessionId(), "repo", req.GetRepo(), "podName", podName,
		"workerImage", workerImage, "sidecarImage", sidecarImage)
	return &agentfleetv1.CreateWorkerPodResponse{
		PodName:                  podName,
		WorkerImage:              workerImage,
		SidecarImage:             sidecarImage,
		DefinitionProfileApplied: definition != nil,
		CharacterApplied:         memory != nil && definition == nil,
		VaultTokenApplied:        true,
		GenomeApplied:            true,
		FleetVersion:             s.version,
	}, nil
}

// prepareClaudeHome makes a session's claude-home and lays fleet-shared into
// it (or, for a definition pod, removes it). On failure it returns the CRASHED
// message prefix, reported by the caller once the repo fetch has joined.
func (s *Server) prepareClaudeHome(ctx context.Context, sessionID string, definition bool) (string, error) {
	sessAttr := attribute.String("session_id", sessionID)
	// Fatal, and deliberately outside the fleet-shared block below: the pod
	// cannot start at all without a writable claude-home (see
	// git.EnsureClaudeHome), so failing here beats creating a pod that will
	// crash-loop on its entrypoint's plugin copy.
	if err := spans.Do(ctx, "warm.ensure_claude_home", func(context.Context) error {
		return s.git.EnsureClaudeHome(sessionID)
	}, sessAttr); err != nil {
		return "claude-home setup failed: ", fmt.Errorf("ensure claude home: %w", err)
	}

	// Best-effort, unlike the clone/worktree steps above: stale or
	// momentarily missing fleet-shared skills/context is a degraded worker
	// session, not a broken one, so a sync failure here logs and continues
	// rather than failing the whole dispatch (docs/adr/0032).
	//
	// Seeded into this session's OWN claude-home rather than one directory
	// shared by every pod. That is what removes the rsync --delete race
	// docs/adr/0048 §4 describes: the old layout rewrote settings.json and
	// skills/ under other sessions mid-turn, with no lock. Here it is written
	// once, before the pod exists, and nothing touches it again while the
	// session is live.
	//
	// The fleet-shared clone itself is refreshed in the background
	// (git.Manager.RefreshFleetShared), so this is the rsyncs alone once the
	// provisioner has refreshed it once.
	//
	// Never for a definition pod (docs/adr/0064): fleet-shared's settings.json
	// pre-approves arbitrary-exec Bash (`go run`, `bun x`, ...) that would never
	// reach canUseTool. It gets the image's baked plugins until P2's genome.
	// Fatal, not best-effort: a copy an older replica left behind is removed,
	// or no pod is built.
	if definition {
		if err := spans.Do(ctx, "warm.remove_fleet_shared", func(context.Context) error {
			return s.git.RemoveFleetShared(sessionID)
		}, sessAttr); err != nil {
			return "claude-home setup failed: ", fmt.Errorf("remove fleet-shared: %w", err)
		}
	} else if s.fleetSharedRepoURL != "" {
		s.reportEvent(ctx, sessionID, agentfleetv1.SessionKind_SESSION_KIND_WORKER, agentfleetv1.PodPhase_POD_PHASE_PROVISIONING, "", "syncing fleet-shared skills")
		if err := s.git.SyncFleetShared(ctx, s.fleetSharedRepoURL, s.fleetSharedBranch, s.git.ClaudeHomePath(sessionID)); err != nil {
			slog.Warn("grpcserver: fleet-shared sync failed, continuing with a possibly-stale copy", "sessionId", sessionID, "error", err)
		}
	}
	return "", nil
}

// podLifetime caps every session pod's wall-clock life, so its vault token
// always expires (docs/adr/0065, 0075 §7). Not limits.timeout, which is
// core's idle timeout for the session: a pod in active use lives until this
// cap, then the next message re-warms with a fresh token.
const podLifetime = 12 * time.Hour

// mintDefinitionToken reconciles the definition's vault, then mints this
// pod's token. The caller holds the vault's lock.
func (s *Server) mintDefinitionToken(ctx context.Context, sessionID string, d *agentfleetv1.DefinitionPodProfile) (token, label string, deadline int64, err error) {
	if err := s.k8sc.EgressLockPresent(ctx); err != nil {
		return "", "", 0, status.Error(codes.FailedPrecondition, err.Error())
	}
	if err := s.reconcileVaultLocked(ctx, d.GetVault()); err != nil {
		return "", "", 0, status.Error(codes.FailedPrecondition, "vault: "+err.Error())
	}
	return s.mintSessionToken(ctx, sessionID, d.GetName())
}

// mintRepoToken reconciles owner's vault, then mints this pod's token on it.
// No egress lock: a repo pod's egress is open (docs/adr/0075 §7). The caller
// holds the vault's lock.
func (s *Server) mintRepoToken(ctx context.Context, sessionID, owner string, readOnly bool) (token, label string, deadline int64, err error) {
	if err := s.reconcileOwnerLocked(ctx, owner, readOnly); err != nil {
		return "", "", 0, status.Error(codes.FailedPrecondition, "vault: "+err.Error())
	}
	return s.mintSessionToken(ctx, sessionID, ownerVaultFor(owner, readOnly))
}

// repoReadOnly is the one trust wall (docs/adr/0091 §4): a repo pod writes only with C, and never as a reviewer.
// Fails closed: an empty or unknown set holds no C. The owner's infra-write switch OFF (infraReadOnly, set by core,
// docs/adr/0091 §2) also makes every pod on infra-bootstrap read-only: that repo's work lands only as a PR.
func repoReadOnly(role, trustSet, repo string, infraReadOnly bool) bool {
	return !holdsWrite(role, trustSet) || infraReadOnly && repo == infraRepo
}

// holdsWrite is C in the stored set, never for a reviewer: the forge write vault and the fleet-agent ServiceAccount
// (cluster write in fleet-sandbox) follow it. Empty or unknown fails closed.
func holdsWrite(role, trustSet string) bool {
	return role != "reviewer" && strings.Contains(trustSet, "C")
}

// infraRepo is the cluster IaC repo the infra-write switch guards.
// ponytail: matched by repos-table name; a `name:` override in fleet-repo-overrides pointing the IaC repo at another
// name would bypass the switch. Match on the forge path from RepoUrl if that ever happens.
const infraRepo = "infra-bootstrap"

func ownerVaultFor(owner string, readOnly bool) string {
	if readOnly {
		return vault.OwnerReadVault(owner)
	}
	return vault.OwnerVault(owner)
}

// mintSessionToken publishes the vault CA and mints a pod's token on vault
// v. The pod's deadline is podLifetime; the token lives 60s longer
// (activeDeadlineSeconds counts from the Job's startTime, set at create: ms
// of skew). The caller holds v's lock, after reconciling it.
func (s *Server) mintSessionToken(ctx context.Context, sessionID, v string) (token, label string, deadline int64, err error) {
	var pem []byte
	err = spans.Do(ctx, "warm.vault_ca", func(ctx context.Context) (err error) {
		pem, err = s.vault.CA(ctx)
		return err
	})
	if err == nil {
		err = spans.Do(ctx, "warm.ensure_vault_ca", func(ctx context.Context) error { return s.k8sc.EnsureVaultCA(ctx, pem) })
	}
	if err != nil {
		return "", "", 0, status.Error(codes.Unavailable, "vault CA: "+err.Error())
	}
	deadline = int64(podLifetime.Seconds())
	label = sessionID + "." + strconv.FormatInt(time.Now().UnixMilli(), 10)
	err = spans.Do(ctx, "warm.vault_mint", func(ctx context.Context) (err error) {
		token, err = s.vault.Mint(ctx, v, label, time.Duration(deadline+60)*time.Second)
		return err
	}, attribute.String("vault", v))
	if err != nil {
		return "", "", 0, status.Error(codes.Unavailable, err.Error())
	}
	return token, label, deadline, nil
}

// reconcileVault reconciles one vault. After a widening has revoked every
// session on it, the definition's live Jobs are deleted: their pods would
// otherwise sit on a dead token (407) until their lifetime cap, and core's
// WarmIfIdle never re-warms a live phase. Gone, core's pod-phase reconcile
// marks them TERMINATED (<=60s) and the next message re-warms at the new spec.
// All under the vault's lock, which a warm holds through its Job create, so
// the listing sees every pod minted before the revoke and none after.
func (s *Server) reconcileVault(ctx context.Context, v *agentfleetv1.VaultSpec) error {
	defer s.vault.Lock(v.GetName())()
	return s.reconcileVaultLocked(ctx, v)
}

func (s *Server) reconcileVaultLocked(ctx context.Context, v *agentfleetv1.VaultSpec) error {
	widened, err := s.vault.Reconcile(ctx, vaultSpec(v))
	return s.endWidened(ctx, v.GetName(), widened, err)
}

// reconcileOwnerLocked reconciles owner's vault with a fresh-enough owner
// token (docs/adr/0075 §7). A mint failure writes nothing. The caller holds
// the vault's lock.
func (s *Server) reconcileOwnerLocked(ctx context.Context, owner string, readOnly bool) error {
	// No App token falls back to the vault's mounted GH_OWNER_<OWNER> file
	// (ReconcileOwner); with neither, the App's error is the one that says why.
	var tok string
	var mintErr error
	if s.gh == nil {
		mintErr = errors.New("no forge: repo pods have no credentials")
	} else if mintErr = spans.Do(ctx, "warm.github_owner_token", func(ctx context.Context) (err error) {
		tok, err = s.gh.OwnerToken(ctx, owner, readOnly)
		return err
	}, attribute.String("owner", owner)); mintErr != nil {
		tok = ""
	}
	var widened bool
	err := spans.Do(ctx, "warm.vault_reconcile_owner", func(ctx context.Context) (err error) {
		widened, err = s.vault.ReconcileOwner(ctx, owner, tok, readOnly)
		return err
	}, attribute.String("owner", owner))
	if err != nil && mintErr != nil {
		return fmt.Errorf("%w (%v)", mintErr, err)
	}
	if mintErr != nil {
		slog.Warn("grpcserver: owner token mint failed, using the mounted file", "owner", owner, "error", mintErr)
	}
	return s.endWidened(ctx, ownerVaultFor(owner, readOnly), widened, err)
}

// endWidened deletes the live Jobs on vault name after a widening revoked
// their tokens.
func (s *Server) endWidened(ctx context.Context, name string, widened bool, err error) error {
	if !widened {
		return err
	}
	jobs, lerr := s.k8sc.ListWorkerJobsByLabel(ctx)
	if lerr != nil {
		return errors.Join(err, fmt.Errorf("vault %s widened, listing its pods to end them: %w", name, lerr))
	}
	for _, j := range jobs {
		if j.Vault() != name || j.Terminal() {
			continue
		}
		slog.Info("grpcserver: vault widened, ending a pod on its revoked token", "vault", name, "sessionId", j.TaskID)
		if derr := s.k8sc.DeleteWorkerJob(ctx, j.TaskID); derr != nil {
			err = errors.Join(err, derr)
		}
	}
	return err
}

func vaultSpec(v *agentfleetv1.VaultSpec) vault.Spec {
	out := vault.Spec{Name: v.GetName(), ReadOnly: v.GetReadOnly()}
	for _, svc := range v.GetServices() {
		out.Services = append(out.Services, vault.Service{Host: svc.GetHost(), Paths: svc.GetPaths(), Secret: svc.GetSecret()})
	}
	return out
}

// ReconcileVaults makes every listed vault match its spec and empties every
// other vault this provisioner administers (docs/adr/0065 §2): the request is
// core's full desired set. Errors are per vault, never a value.
func (s *Server) ReconcileVaults(ctx context.Context, req *agentfleetv1.ReconcileVaultsRequest) (*agentfleetv1.ReconcileVaultsResponse, error) {
	s.specsMu.Lock()
	s.specs = req.GetVaults()
	s.specsMu.Unlock()
	out := &agentfleetv1.ReconcileVaultsResponse{}
	keep := map[string]bool{}
	for _, v := range req.GetVaults() {
		keep[v.GetName()] = true
		res := &agentfleetv1.VaultResult{Name: v.GetName()}
		if err := s.reconcileVault(ctx, v); err != nil {
			res.Error = err.Error()
		}
		out.Results = append(out.Results, res)
	}
	if err := s.vault.Prune(ctx, keep); err != nil {
		out.PruneError = err.Error()
	}
	return out, nil
}

// RefreshVaults re-reconciles every owner vault and core's last vault set, so
// each gets its re-minted GitHub token even while core's tick is stalled
// (docs/adr/0075 §5). Unchanged values cost reads only. Owner vaults need no
// core. Before core's first set (just after a restart) no definition vault is
// refreshed; tokens already pushed last up to 1h.
//
// ponytail: specs live in memory; a provisioner restart while core is down
// refreshes no definition vault until core returns.
func (s *Server) RefreshVaults(ctx context.Context) {
	if s.gh != nil {
		owners, err := s.gh.Owners(ctx)
		if err != nil {
			slog.Error("grpcserver: owner vault refresh", "error", err)
		}
		for _, o := range owners {
			for _, readOnly := range []bool{false, true} {
				unlock := s.vault.Lock(ownerVaultFor(o, readOnly))
				if err := s.reconcileOwnerLocked(ctx, o, readOnly); err != nil {
					slog.Error("grpcserver: owner vault refresh", "owner", o, "readOnly", readOnly, "error", err)
				}
				unlock()
			}
		}
	}
	s.specsMu.Lock()
	names := make([]string, 0, len(s.specs))
	for _, v := range s.specs {
		names = append(names, v.GetName())
	}
	s.specsMu.Unlock()
	for _, name := range names {
		if err := s.refreshVault(ctx, name); err != nil {
			slog.Error("grpcserver: vault refresh", "vault", name, "error", err)
		}
	}
}

// refreshVault re-reads the spec under the vault's lock. ReconcileVaults
// publishes its set before taking any vault lock, so a refresh that waited
// on the lock sees core's newest spec, never a stale snapshot that would
// narrow the vault, re-widen it, or bring back a pruned one.
func (s *Server) refreshVault(ctx context.Context, name string) error {
	defer s.vault.Lock(name)()
	s.specsMu.Lock()
	var cur *agentfleetv1.VaultSpec
	for _, v := range s.specs {
		if v.GetName() == name {
			cur = v
		}
	}
	s.specsMu.Unlock()
	if cur == nil {
		return nil // core dropped it meanwhile
	}
	return s.reconcileVaultLocked(ctx, cur)
}

// TearDownSession is opportunistic by design (docs/adr/0020's Consequences
// — core calls this unconditionally on every terminal task status, for
// both kinds, and "nothing to tear down" is a correct, expected no-op, not
// an error).
func (s *Server) TearDownSession(ctx context.Context, req *agentfleetv1.TearDownSessionRequest) (*agentfleetv1.TearDownSessionResponse, error) {
	// `kind` is no longer branched on. It distinguished a worker pod from an
	// e2e sandbox, and there is no sandbox (docs/adr/0048 §6) — a session has
	// exactly one pod. The field stays on the wire so a rolling deploy where
	// one side is older still parses; it just selects nothing.
	return s.tearDownWorker(ctx, req.GetSessionId())
}

// replaceTerminalWorkerJob deletes the session's finished Job, and waits for
// its name to free, so a warm can reuse it. A live Job is left alone (the
// create then refuses it). docs/adr/0065: a definition Job's token is revoked
// first and must land, since the kept pod's env holds it; before this warm's
// mint, so a same-millisecond label can never be the new token's.
func (s *Server) replaceTerminalWorkerJob(ctx context.Context, taskID string) error {
	job, exists, err := s.k8sc.GetWorkerJob(ctx, taskID)
	if err != nil || !exists || !job.Terminal() {
		return err
	}
	if job.Vault() != "" && job.VaultLabel != "" {
		if err := s.vault.Revoke(ctx, job.Vault(), job.VaultLabel); err != nil {
			return err
		}
	}
	if err := s.k8sc.DeleteWorkerJob(ctx, taskID); err != nil {
		return err
	}
	// Foreground deletion keeps the Job until its pod is gone.
	return wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		_, exists, err := s.k8sc.GetWorkerJob(ctx, taskID)
		return !exists, err
	})
}

// tearDownWorker deletes the Job and nothing else. It deliberately does not
// touch the session's disk: a stopped session must stay resumable, and the
// only thing that reclaims its PVC and SDK state is the retention GC, through
// SweepSession.
//
// It has never touched git state either (reliability-findings.md #2) — an
// earlier version ran an unconditional `branch -D` here and destroyed the only
// reference to a never-pushed branch's commits whenever teardown followed a
// failed push. There is no branch for it to delete now in any case.
func (s *Server) tearDownWorker(ctx context.Context, taskID string) (*agentfleetv1.TearDownSessionResponse, error) {
	job, exists, err := s.k8sc.GetWorkerJob(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if !exists {
		// A failed warm may have left an unowned credential Secret.
		s.k8sc.DeleteCredSecret(ctx, taskID)
		return &agentfleetv1.TearDownSessionResponse{TornDown: false}, nil
	}
	// docs/adr/0065, 0075 §7: a pod's token dies before the pod, exactly that
	// token (the label is on the Job). Best-effort (own 3s budget): its TTL
	// bounds a miss, and a Job already gone was revoked when it went terminal
	// (reconcile) or never got one.
	if job.Vault() != "" && job.VaultLabel != "" {
		if err := s.vault.Revoke(ctx, job.Vault(), job.VaultLabel); err != nil {
			slog.Warn("grpcserver tearDownWorker: vault revoke failed, the token's TTL bounds it", "sessionId", taskID, "error", err)
		}
	}
	if err := s.k8sc.DeleteWorkerJob(ctx, taskID); err != nil {
		return nil, err
	}
	// Foreground deletion keeps the Job until its pod is gone. Return only then: core's takeDown warms right after
	// this call, and ListWorkerPods hides a Job being deleted, so a caller could not otherwise tell the pod is
	// still up and the warm would be refused "a worker pod is still running" with the old pod's vault.
	if err := wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 90*time.Second, true, func(ctx context.Context) (bool, error) { // under core's 2 min call timeout, so this error is the one core sees
		_, exists, err := s.k8sc.GetWorkerJob(ctx, taskID)
		return !exists, err
	}); err != nil {
		return nil, fmt.Errorf("waiting for the worker pod to go: %w", err)
	}
	s.reportEvent(ctx, taskID, agentfleetv1.SessionKind_SESSION_KIND_WORKER, agentfleetv1.PodPhase_POD_PHASE_TERMINATED, "", "")
	// Whatever this session was publishing stops being published. Best-effort
	// and unconditional: most sessions never call expose(), so "nothing to
	// remove" is the common case, not a failure.
	if err := s.k8sc.UnexposeSession(ctx, taskID); err != nil {
		slog.Warn("grpcserver tearDownWorker: unexpose failed", "sessionId", taskID, "error", err)
	}
	slog.Info("grpcserver tearDownWorker", "sessionId", taskID)
	return &agentfleetv1.TearDownSessionResponse{TornDown: true}, nil
}

// ListWorkerPods reports which sessions Kubernetes says have a live worker
// Job. Core reconciles pod_phase against this every 60s — the safety net that
// replaces the deleted heartbeat (docs/adr/0048).
//
// A pushed pod event can be dropped, most plausibly while core itself is
// restarting, which is precisely when a deploy is under way. A dropped
// TERMINATED would leave a finished session holding a concurrency slot
// forever; reconciling against this makes that self-heal in a minute instead
// of never.
func (s *Server) ListWorkerPods(ctx context.Context, _ *agentfleetv1.ListWorkerPodsRequest) (*agentfleetv1.ListWorkerPodsResponse, error) {
	jobs, err := s.k8sc.ListWorkerJobsByLabel(ctx)
	if err != nil {
		return nil, fmt.Errorf("list worker jobs: %w", err)
	}
	out := make([]*agentfleetv1.LiveWorkerPod, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, &agentfleetv1.LiveWorkerPod{
			SessionId: j.TaskID,
			PodName:   j.JobName,
			Phase:     j.Phase,
		})
	}
	return &agentfleetv1.ListWorkerPodsResponse{Pods: out}, nil
}

// GetVersion answers "what build is the provisioner, and what will it stamp
// onto the next pod?". Process-local constants only — no Kubernetes call, so
// the dashboard's 5s topology poll can ask on every tick.
func (s *Server) GetVersion(_ context.Context, _ *agentfleetv1.GetVersionRequest) (*agentfleetv1.GetVersionResponse, error) {
	worker, sidecar := s.k8sc.ResolveImages("")
	return &agentfleetv1.GetVersionResponse{
		Version:      s.version,
		WorkerImage:  worker,
		SidecarImage: sidecar,
		// Names only: the values never leave this process.
		GatewayKeyNames: s.k8sc.GatewayKeyNames(),
	}, nil
}

// ListDefinitionFiles is core's definitions sync source (docs/adr/0062). The
// ref defaults to this provisioner's own release tag, so definitions ship with
// the core release that judges them instead of going live on merge to main.
// Fails closed: no source, no ref or any read error is an error.
func (s *Server) ListDefinitionFiles(ctx context.Context, _ *agentfleetv1.ListDefinitionFilesRequest) (*agentfleetv1.ListDefinitionFilesResponse, error) {
	if s.fleetSharedRepoURL == "" {
		return nil, status.Error(codes.FailedPrecondition, "FLEET_SHARED_REPO_URL is unset: no definitions source")
	}
	ref := s.definitionsRef
	if ref == "" {
		var ok bool
		if ref, ok = releaseRef(s.version); !ok {
			return nil, status.Error(codes.FailedPrecondition, "a dev build has no release tag to read definitions at: set FLEET_DEFINITIONS_REF")
		}
	}
	files, sha, err := s.git.ReadDefinitions(ctx, s.fleetSharedRepoURL, ref)
	if err != nil {
		// git.Manager.run puts git's own stderr in here: the whole diagnostic.
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	out := &agentfleetv1.ListDefinitionFilesResponse{Sha: sha}
	for p, b := range files {
		out.Files = append(out.Files, &agentfleetv1.DefinitionFile{Path: p, Content: b})
	}
	return out, nil
}

var (
	reviewRepoRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	headSHARe    = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// PostReview posts a reviewer definition's review with the App (ADR-0082
// slice 5). core has checked the caller, its thread and the body; the shape
// is re-checked here, the trust boundary. Which event GitHub gets is the
// forge's call (its PostReview), not the request's.
func (s *Server) PostReview(ctx context.Context, req *agentfleetv1.PostReviewRequest) (*agentfleetv1.PostReviewResponse, error) {
	owner, repo, _ := strings.Cut(req.GetRepo(), "/")
	switch v := req.GetVerdict(); {
	case !reviewRepoRe.MatchString(req.GetRepo()) || strings.Trim(owner, ".") == "" || strings.Trim(repo, ".") == "":
		return nil, status.Errorf(codes.InvalidArgument, "repo %q is not owner/name", req.GetRepo())
	case req.GetPr() <= 0:
		return nil, status.Error(codes.InvalidArgument, "pr must be positive")
	case !headSHARe.MatchString(req.GetHeadSha()):
		return nil, status.Error(codes.InvalidArgument, "head_sha must be 40 lowercase hex")
	case v != "approve" && v != "changes" && v != "comment":
		return nil, status.Errorf(codes.InvalidArgument, "verdict %q is not approve, changes or comment", v)
	}
	if s.gh == nil {
		return nil, status.Error(codes.FailedPrecondition, "no forge: reviews cannot be posted")
	}
	r := forge.Review{Owner: owner, Repo: repo, PR: req.GetPr(), HeadSHA: req.GetHeadSha(), Verdict: req.GetVerdict(), Body: req.GetBody()}
	for _, c := range req.GetComments() {
		r.Comments = append(r.Comments, forge.ReviewComment{Path: c.GetPath(), Line: c.GetLine(), Body: c.GetBody()})
	}
	p, err := s.gh.PostReview(ctx, r)
	// A 4xx but 429 will answer the same next time (a moved head, a refused review):
	// FailedPrecondition, so the agent does not retry it. Unavailable is for
	// GitHub or the network failing.
	var se *forge.StatusError
	if errors.Is(err, forge.ErrNotOpen) || errors.Is(err, forge.ErrStaleHead) || errors.As(err, &se) && se.Status < 500 && se.Status != http.StatusTooManyRequests {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	slog.Info("grpcserver PostReview", "repo", req.GetRepo(), "pr", req.GetPr(), "verdict", req.GetVerdict(), "event", p.Event, "status", p.Status, "url", p.URL)
	return &agentfleetv1.PostReviewResponse{ReviewUrl: p.URL, Event: p.Event, StatusState: p.Status}, nil
}

var branchRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)

// validBranch: letters, digits, ._/- and git check-ref-format's rules (no "..", "//", a segment starting
// with "." or ending ".lock", a trailing "/" or "."), so it is safe in an API path unescaped.
func validBranch(b string) bool {
	if !branchRe.MatchString(b) || strings.Contains(b, "..") || strings.Contains(b, "//") ||
		strings.HasSuffix(b, "/") || strings.HasSuffix(b, ".") {
		return false
	}
	for _, seg := range strings.Split(b, "/") {
		if strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".lock") {
			return false
		}
	}
	return true
}

// OpenPullRequest opens an owner-approved card's PR (docs/adr/0086 §4). core has checked the card, its
// hash and the writer's trust; the shape is re-checked here, the trust boundary, and the branch must still
// be at the approved commit.
func (s *Server) OpenPullRequest(ctx context.Context, req *agentfleetv1.OpenPullRequestRequest) (*agentfleetv1.OpenPullRequestResponse, error) {
	owner, repo, _ := strings.Cut(req.GetRepo(), "/")
	switch {
	case !reviewRepoRe.MatchString(req.GetRepo()) || strings.Trim(owner, ".") == "" || strings.Trim(repo, ".") == "":
		return nil, status.Errorf(codes.InvalidArgument, "repo %q is not owner/name", req.GetRepo())
	case !validBranch(req.GetBranch()):
		return nil, status.Error(codes.InvalidArgument, "branch is not a valid branch name")
	case !headSHARe.MatchString(req.GetHeadSha()):
		return nil, status.Error(codes.InvalidArgument, "head_sha must be 40 lowercase hex")
	case req.GetTitle() == "":
		return nil, status.Error(codes.InvalidArgument, "title is required")
	}
	if s.gh == nil {
		return nil, status.Error(codes.FailedPrecondition, "no forge: a pull request cannot be opened")
	}
	u, err := s.gh.OpenPR(ctx, owner, repo, req.GetBranch(), req.GetHeadSha(), req.GetTitle(), req.GetBody())
	var se *forge.StatusError
	if errors.Is(err, forge.ErrStaleHead) || errors.Is(err, forge.ErrNotOpen) || errors.Is(err, forge.ErrRefused) || errors.As(err, &se) && se.Status < 500 && se.Status != http.StatusTooManyRequests {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	slog.Info("grpcserver OpenPullRequest", "repo", req.GetRepo(), "branch", req.GetBranch(), "url", u)
	return &agentfleetv1.OpenPullRequestResponse{Url: u}, nil
}

// CreateIssue opens a standing character's issue (docs/adr/0084 §6). core has checked the definition owns the repo;
// the shape is re-checked here, the trust boundary.
func (s *Server) CreateIssue(ctx context.Context, req *agentfleetv1.CreateIssueRequest) (*agentfleetv1.CreateIssueResponse, error) {
	owner, repo, _ := strings.Cut(req.GetRepo(), "/")
	switch {
	case !reviewRepoRe.MatchString(req.GetRepo()) || strings.Trim(owner, ".") == "" || strings.Trim(repo, ".") == "":
		return nil, status.Errorf(codes.InvalidArgument, "repo %q is not owner/name", req.GetRepo())
	case req.GetTitle() == "" || strings.ContainsAny(req.GetTitle(), "\r\n"):
		return nil, status.Error(codes.InvalidArgument, "title is required and one line")
	}
	if s.gh == nil {
		return nil, status.Error(codes.FailedPrecondition, "no forge: an issue cannot be opened")
	}
	u, err := s.gh.CreateIssue(ctx, owner, repo, req.GetTitle(), req.GetBody())
	var se *forge.StatusError
	if errors.As(err, &se) && se.Status < 500 && se.Status != http.StatusTooManyRequests {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	slog.Info("grpcserver CreateIssue", "repo", req.GetRepo(), "url", u)
	return &agentfleetv1.CreateIssueResponse{Url: u}, nil
}

// forgeProse is the forge's author-filtered issue and PR surface; nil on a forge without one (the GitHub App).
func (s *Server) forgeProse(repo string) (forge.Prose, string, string, error) {
	owner, name, _ := strings.Cut(repo, "/")
	if !reviewRepoRe.MatchString(repo) || strings.Trim(owner, ".") == "" || strings.Trim(name, ".") == "" {
		return nil, "", "", status.Errorf(codes.InvalidArgument, "repo %q is not owner/name", repo)
	}
	p, ok := s.gh.(forge.Prose)
	if s.gh == nil || !ok {
		return nil, "", "", status.Error(codes.FailedPrecondition, "this forge has no author-filtered issue reads")
	}
	return p, owner, name, nil
}

// forgeProseErr maps a forge failure: a refusal (kind, state, untrusted author) or a 4xx is final, the rest retryable.
func forgeProseErr(err error) error {
	var se *forge.StatusError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, forge.ErrRefused):
		return status.Error(codes.PermissionDenied, err.Error())
	case errors.As(err, &se) && se.Status < 500 && se.Status != http.StatusTooManyRequests:
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	return status.Error(codes.Unavailable, err.Error())
}

func toForgeItem(it forge.Item) *agentfleetv1.ForgeItem {
	out := &agentfleetv1.ForgeItem{Number: it.Number, Title: it.Title, Author: it.Author, State: it.State, Labels: it.Labels, Body: it.Body}
	for _, c := range it.Comments {
		out.Comments = append(out.Comments, &agentfleetv1.ForgeItemComment{Author: c.Author, Body: c.Body})
	}
	return out
}

// ListForgeItems lists issues or pulls with every untrusted author's title withheld. The filter lives in the forge
// client, below this handler, so no caller (core, a test) can skip it.
func (s *Server) ListForgeItems(ctx context.Context, req *agentfleetv1.ListForgeItemsRequest) (*agentfleetv1.ListForgeItemsResponse, error) {
	p, owner, name, err := s.forgeProse(req.GetRepo())
	if err != nil {
		return nil, err
	}
	items, err := p.ListItems(ctx, owner, name, req.GetKind(), req.GetState())
	if err != nil {
		return nil, forgeProseErr(err)
	}
	out := &agentfleetv1.ListForgeItemsResponse{}
	for _, it := range items {
		out.Items = append(out.Items, toForgeItem(it))
	}
	return out, nil
}

// ReadForgeItem returns one item with its comments, each untrusted author's prose withheld.
func (s *Server) ReadForgeItem(ctx context.Context, req *agentfleetv1.ReadForgeItemRequest) (*agentfleetv1.ReadForgeItemResponse, error) {
	p, owner, name, err := s.forgeProse(req.GetRepo())
	if err != nil {
		return nil, err
	}
	it, err := p.ReadItem(ctx, owner, name, req.GetKind(), req.GetNumber())
	if err != nil {
		return nil, forgeProseErr(err)
	}
	return &agentfleetv1.ReadForgeItemResponse{Item: toForgeItem(it)}, nil
}

// CommentForgeItem comments on an item whose author is trusted, and refuses any other.
func (s *Server) CommentForgeItem(ctx context.Context, req *agentfleetv1.CommentForgeItemRequest) (*agentfleetv1.CommentForgeItemResponse, error) {
	p, owner, name, err := s.forgeProse(req.GetRepo())
	if err != nil {
		return nil, err
	}
	if req.GetBody() == "" {
		return nil, status.Error(codes.InvalidArgument, "body is required")
	}
	u, err := p.CommentItem(ctx, owner, name, req.GetNumber(), req.GetBody())
	if err != nil {
		return nil, forgeProseErr(err)
	}
	slog.Info("grpcserver CommentForgeItem", "repo", req.GetRepo(), "number", req.GetNumber(), "url", u)
	return &agentfleetv1.CommentForgeItemResponse{Url: u}, nil
}

// ReadForgeCI answers forge_ci. The forge client builds every URL from validated names and integers.
func (s *Server) ReadForgeCI(ctx context.Context, req *agentfleetv1.ReadForgeCIRequest) (*agentfleetv1.ReadForgeCIResponse, error) {
	owner, name, _ := strings.Cut(req.GetRepo(), "/")
	if !reviewRepoRe.MatchString(req.GetRepo()) || strings.Trim(owner, ".") == "" || strings.Trim(name, ".") == "" {
		return nil, status.Errorf(codes.InvalidArgument, "repo %q is not owner/name", req.GetRepo())
	}
	ci, ok := s.gh.(forge.CI)
	if s.gh == nil || !ok {
		return nil, status.Error(codes.FailedPrecondition, "this forge has no CI reads")
	}
	res, err := ci.ReadCI(ctx, owner, name, forge.CIQuery{Kind: req.GetKind(), Ref: req.GetRef()})
	if err != nil {
		return nil, forgeProseErr(err)
	}
	out := &agentfleetv1.ReadForgeCIResponse{}
	for _, r := range res.Runs {
		out.Runs = append(out.Runs, &agentfleetv1.ForgeCIRun{Id: r.ID, Status: r.Status, Workflow: r.Workflow, Event: r.Event,
			HeadSha: r.HeadSHA, Created: r.Created, TriggerUser: r.TriggerUser, Title: r.Title})
	}
	for _, st := range res.Statuses {
		out.Statuses = append(out.Statuses, &agentfleetv1.ForgeCIStatus{Context: st.Context, State: st.State, TargetHost: st.TargetHost, Description: st.Description, Creator: st.Creator})
	}
	return out, nil
}

// ListGitHubRepos is core's repos sync source (docs/adr/0074, amended by
// 0075 §4): every repo of the ukubi-fleet App's allowlisted installations.
// A failed listing is an error, never a shorter list.
func (s *Server) ListGitHubRepos(ctx context.Context, _ *agentfleetv1.ListGitHubReposRequest) (*agentfleetv1.ListGitHubReposResponse, error) {
	if s.gh == nil {
		return nil, status.Error(codes.FailedPrecondition, "no GitHub client: repos sync source is unset")
	}
	list, err := s.gh.ListRepos(ctx)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	out := &agentfleetv1.ListGitHubReposResponse{}
	for _, r := range list {
		out.Repos = append(out.Repos, &agentfleetv1.GitHubRepo{
			Id: r.ID, FullName: r.FullName, Name: r.Name, CloneUrl: r.CloneURL, DefaultBranch: r.DefaultBranch,
		})
	}
	return out, nil
}

// ownerRe is a login an owner vault can be named after: letters, digits, hyphens.
var ownerRe = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

// repoOwner is the <owner> of repos.url's .../<owner>/<repo>[.git]. A URL
// must be https://<forgeHost>/: the owner's token is for the forge only.
// A bare path is a test's local origin.
func repoOwner(repoURL, forgeHost string) (string, error) {
	if strings.Contains(repoURL, "://") && !strings.HasPrefix(strings.ToLower(repoURL), "https://"+strings.ToLower(forgeHost)+"/") {
		return "", fmt.Errorf("repo url %q is not on https://%s: no owner vault (docs/adr/0075 §7)", repoURL, forgeHost)
	}
	parts := strings.Split(strings.TrimSuffix(strings.TrimSuffix(repoURL, "/"), ".git"), "/")
	if len(parts) < 3 || !ownerRe.MatchString(parts[len(parts)-2]) {
		return "", fmt.Errorf("repo url %q names no forge owner: no owner vault (docs/adr/0075 §7)", repoURL)
	}
	return parts[len(parts)-2], nil
}

func (s *Server) reportEvent(ctx context.Context, taskID string, kind agentfleetv1.SessionKind, phase agentfleetv1.PodPhase, podName, message string) {
	// A blocking RPC back to core: its own span, to see what the progress
	// reports cost the warm.
	ctx, end := spans.Start(ctx, "warm.report_event", attribute.String("session_id", taskID), attribute.String("event", phase.String()))
	defer end(nil)
	s.core.ReportEvent(ctx, &agentfleetv1.PodEvent{
		SessionId: taskID,
		Kind:      kind,
		Phase:     phase,
		PodName:   podName,
		Message:   message,
	})
}

// lockVault takes name's vault lock, the wait showing as its own span: two
// warms on one owner's vault queue here.
func (s *Server) lockVault(ctx context.Context, name string) (unlock func()) {
	_, end := spans.Start(ctx, "warm.vault_lock_wait", attribute.String("vault", name))
	defer end(nil)
	return s.vault.Lock(name)
}

// releaseRef is the release tag a version names. The image bakes FLEET_VERSION from ukubi-ci's version-arg: X.Y.Z
// on a release, X.Y.Z+<sha> for a default-branch build that is no release (its last release's definitions are the
// ones that apply), X.Y.Z-dev+<sha> off the default branch, and "dev" or nothing locally. Only the first two name a
// tag.
func releaseRef(version string) (string, bool) {
	if version == "" || version == "dev" || strings.Contains(version, "-dev") {
		return "", false
	}
	ref, _, _ := strings.Cut(version, "+")
	if ref == "0.0.0" { // a build before the first release
		return "", false
	}
	return ref, true
}
