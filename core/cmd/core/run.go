package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/MohammadBnei/ukubi-go/telemetry"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
	"github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1/agentfleetv1connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/agentsvc"
	"github.com/MohammadBnei/agent-fleet/core/internal/announce"
	"github.com/MohammadBnei/agent-fleet/core/internal/auth"
	"github.com/MohammadBnei/agent-fleet/core/internal/bridgeclient"
	"github.com/MohammadBnei/agent-fleet/core/internal/cardevents"
	"github.com/MohammadBnei/agent-fleet/core/internal/config"
	"github.com/MohammadBnei/agent-fleet/core/internal/confirm"
	"github.com/MohammadBnei/agent-fleet/core/internal/coreserver"
	"github.com/MohammadBnei/agent-fleet/core/internal/dashboard"
	"github.com/MohammadBnei/agent-fleet/core/internal/decisions"
	"github.com/MohammadBnei/agent-fleet/core/internal/definitions"
	"github.com/MohammadBnei/agent-fleet/core/internal/defmodels"
	"github.com/MohammadBnei/agent-fleet/core/internal/discord"
	"github.com/MohammadBnei/agent-fleet/core/internal/dispatch"
	"github.com/MohammadBnei/agent-fleet/core/internal/errkeys"
	"github.com/MohammadBnei/agent-fleet/core/internal/filediff"
	"github.com/MohammadBnei/agent-fleet/core/internal/filestore"
	"github.com/MohammadBnei/agent-fleet/core/internal/grants"
	"github.com/MohammadBnei/agent-fleet/core/internal/journal"
	"github.com/MohammadBnei/agent-fleet/core/internal/lokiclient"
	"github.com/MohammadBnei/agent-fleet/core/internal/metrics"
	"github.com/MohammadBnei/agent-fleet/core/internal/packs"
	"github.com/MohammadBnei/agent-fleet/core/internal/promclient"
	"github.com/MohammadBnei/agent-fleet/core/internal/proposals"
	"github.com/MohammadBnei/agent-fleet/core/internal/provisionerclient"
	"github.com/MohammadBnei/agent-fleet/core/internal/ratings"
	"github.com/MohammadBnei/agent-fleet/core/internal/remediations"
	"github.com/MohammadBnei/agent-fleet/core/internal/repos"
	"github.com/MohammadBnei/agent-fleet/core/internal/schedules"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessionevents"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	"github.com/MohammadBnei/agent-fleet/core/internal/sttclient"
	"github.com/MohammadBnei/agent-fleet/core/internal/switches"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
	"github.com/MohammadBnei/agent-fleet/core/internal/webui"
	"github.com/MohammadBnei/agent-fleet/core/internal/workerspans"
)

func run(ctx context.Context, cfg config.Config, pool *pgxpool.Pool, version string) error {
	// Spans on every Connect and gRPC call, always (docs/adr/0081 §4, amended): ids for the logs and the Trace-Id
	// header with or without a backend, exported only to OTEL_EXPORTER_OTLP_TRACES_ENDPOINT. The first defer, so it
	// runs last: the servers below have drained their calls before the spans are flushed.
	tr, err := newTracing(cfg.TracesEndpoint)
	if err != nil {
		return err
	}
	defer func() {
		if err := tr.Shutdown(); err != nil {
			slog.Warn("traces", "err", err)
		}
	}()
	// Worker spans (docs/adr/0081 §7): same endpoint, a second exporter, nothing without one.
	spanSink, err := workerspans.New(cfg.TracesEndpoint, workerspans.DefaultLimits)
	if err != nil {
		return err
	}
	defer spanSink.Close()
	// The pools' rule (MAX_DEFINITION_SESSIONS < MAX_IN_FLIGHT_TASKS, ...) is config.Load's.
	checkSchema(ctx, pool)
	store := transcript.NewPostgresStore(pool, decisions.OnAppend)
	sessionStore := sessions.NewStore(pool)
	journalStore := journal.NewStore(pool)
	repoStore := repos.NewStore(pool)
	proposalStore := proposals.NewStore(pool)
	scheduleStore := schedules.NewStore(pool)
	// Every consumer below except SetNudge (a *PostgresStore-only method,
	// not part of the transcript.Store interface) goes through this
	// activity-tracking wrapper instead of `store` directly — see its own
	// comment for why this is the one choke point for the idle-timeout
	// backstop's activity signal.
	// Session announcements (docs/adr/0078 §2-3): published to the event
	// bridge for the sessions of clients with announceSessions. Without a
	// bridge (no BRIDGE_URL or no app password file) the announcer only
	// waits; core starts either way.
	var announceClients func() []string
	bridge := bridgeclient.New(cfg.Bridge)
	announcer := announce.New(pool, bridge, func() []string {
		if announceClients == nil {
			return nil
		}
		return announceClients()
	})
	activityStore := newActivityTrackingStore(store, sessionStore, announcer.Nudge)

	if cfg.CoreProvisionerToken == "" {
		slog.Warn("FLEET_CORE_PROVISIONER_TOKEN is unset: the provisioner will reject every call core makes (docs/adr/0069)")
	}
	provisioner, err := provisionerclient.New(cfg.ProvisionerGRPCAddr, cfg.CoreProvisionerToken)
	if err != nil {
		return err
	}
	defer func() { _ = provisioner.Close() }()

	files, err := filestore.New(ctx, filestore.Config{
		Endpoint:  cfg.GarageS3Endpoint,
		Bucket:    cfg.GarageFilesBucket,
		AccessKey: cfg.GarageFilesAccessKey,
		SecretKey: cfg.GarageFilesSecret,
	})
	if err != nil {
		return err
	}

	// Create Loki client for log querying (docs/adr/0013)
	loki := lokiclient.New(cfg.LokiURL)
	prom := promclient.New(cfg.PrometheusURL)

	// Discord is outbound-only now (docs/adr/0048): no slash commands, no
	// threads, no message-content intent, and no relay of transcript entries.
	// It posts that something needs a human and links to the dashboard, where
	// the answering actually happens behind real authentication.
	//
	// The transcript relay and its retry/dead-letter machinery went with the
	// inbound half — there is nothing to deliver at-least-once when the only
	// outbound message is a notification that a durable, queryable row exists.
	var dc *discord.Client
	if cfg.DiscordBotToken != "" {
		dc, err = discord.New(cfg, sessionStore)
		if err != nil {
			return err
		}
		if err := dc.Open(); err != nil {
			return err
		}
		defer func() { _ = dc.Close() }()
	} else {
		slog.Warn("DISCORD_BOT_TOKEN not set — running without Discord notifications (dashboard/gRPC only)")
	}

	hub := dashboard.NewHub()
	go hub.PollLoop(ctx, store, 2*time.Second)

	// The dispatch loop is gone (docs/adr/0048). Nothing claims, nothing is
	// queued, and no nudge is needed: a session's first message provisions
	// its pod synchronously on the request path, so there is no interval to
	// wait out for the common case.
	//
	// What is left runs on a plain ticker because every pass is a check
	// against reality rather than a reaction to an event — reconciling
	// pod_phase against Kubernetes, and four expiry sweeps. 60s: the
	// reconcile pass is the backstop for a dropped pod event, and a minute of
	// a wrongly-held concurrency slot is unnoticeable where "never" was the
	// bug.
	sessionLoop := sessions.NewLoop(sessionStore, provisioner,
		cfg.StopGrace, cfg.StartupStall, cfg.IdleTimeout, cfg.SessionRetention, cfg.TurnStall)
	// Defined agents (docs/adr/0062) sync on the same pass, first run
	// immediate. Its own timeout keeps a slow fetch inside the 60s interval.
	defs := definitions.NewRegistry(pool, provisioner)
	defs.SetCheck(func(heads []definitions.Head) error { return checkSpawnPool(heads, cfg.MaxDefinitionSessions) })
	// After each GOOD sync, the full set of valid definitions' vaults goes to
	// the provisioner, which makes the vaults match git (docs/adr/0065 §2).
	// Core commands, the provisioner executes; core sends key names, never
	// values. Off the sessions loop: a hung vault (30s client budget) must not
	// delay the ordinary-session sweeps, and a tick still running skips the next.
	var vaultErrs string
	var vaultBusy atomic.Bool
	repoOverrides := &repos.Overrides{Path: cfg.RepoOverridesPath}
	var repoSyncBusy, refCacheBusy, packsBusy atomic.Bool
	packStore := packs.NewStore(pool)
	decisionStore := decisions.NewStore(pool)
	// A parked run pinned to a version that is no longer current ends
	// (docs/adr/0070 §6); a registry that cannot tell ends nothing.
	sessionLoop.SetDefinitionHead(func(name string) (string, bool) {
		h, err := defs.Resolve(name)
		return h.SHA, err == nil
	})
	// A character follows its definition (docs/adr/0084 §3).
	sessionLoop.SetStandingHead(defs.Resolve)
	if cfg.AutoRollCharacters && cfg.Version != "" {
		sessionLoop.SetAutoRoll(cfg.Version)
	}
	sessionLoop.SetOnTick(func(ctx context.Context) {
		// Before the sync, which returns early on failure: an expired card
		// must not wait on a healthy registry.
		if _, err := decisionStore.ExpireCards(ctx); err != nil {
			slog.Error("decisions: expire cards failed", "error", err)
		}
		closeIdleThreads(ctx, sessionStore, store)
		if cfg.RepoOverridesPath != "" && repoSyncBusy.CompareAndSwap(false, true) {
			go func() {
				defer repoSyncBusy.Store(false)
				syncRepos(ctx, provisioner, repoStore, repoOverrides)
			}()
		}
		// Its own guard: a hung fetch must not hold up the repos sync. Without overrides there are no repo rows to
		// read the URLs from, so it rides the same condition.
		if cfg.RepoOverridesPath != "" && refCacheBusy.CompareAndSwap(false, true) {
			go func() {
				defer refCacheBusy.Store(false)
				syncReferenceCaches(ctx, provisioner, repoStore)
			}()
		}
		// The reviewed packs have their own sync and guard (docs/adr/0063, ADR-0091 step 12): same listing, same
		// cadence, but a failing definitions sync no longer holds them up, nor they it.
		if packsBusy.CompareAndSwap(false, true) {
			go func() {
				defer packsBusy.Store(false)
				packCtx, cancelPacks := context.WithTimeout(ctx, 30*time.Second)
				defer cancelPacks()
				if err := packStore.Sync(packCtx, provisioner); err != nil {
					slog.Warn("packs: sync failed", "error", err)
				}
			}()
		}
		if err := defs.Sync(ctx); err != nil {
			slog.Error("definitions: sync failed", "error", err)
			return
		}
		if !vaultBusy.CompareAndSwap(false, true) {
			return
		}
		vaults := defs.Vaults()
		go func() {
			defer vaultBusy.Store(false)
			vaultErrs = reconcileVaults(ctx, provisioner, vaults, vaultErrs)
		}()
	})
	// docs/adr/0084 §6: the characters' spawn sub-pools must fit the definition pool. The registry refuses a sync
	// that breaks it (ErrCheck), so such a push never goes live; a bad pair at startup refuses to start. Until a
	// first sync works nothing resolves, so nothing spawns.
	packCtx, cancelPacks := context.WithTimeout(ctx, 30*time.Second)
	if err := packStore.Sync(packCtx, provisioner); err != nil {
		slog.Warn("packs: first sync failed, the loop retries", "error", err)
	}
	cancelPacks()
	syncCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err = defs.Sync(syncCtx)
	cancel()
	if errors.Is(err, definitions.ErrCheck) {
		return err
	} else if err != nil {
		slog.Warn("definitions: first sync failed, the loop retries", "error", err)
	}
	go sessionLoop.Run(ctx, 60*time.Second)

	announceClients = func() []string {
		var names []string
		for _, c := range defs.Clients() {
			if c.Spec.AnnounceSessions {
				names = append(names, c.Name)
			}
		}
		return names
	}
	if cfg.Bridge.URL == "" {
		slog.Info("BRIDGE_URL is unset: no session announcements (docs/adr/0078)")
	}
	go announcer.Run(ctx, 30*time.Second)
	// Card state changes to the bridge (docs/adr/0078 amendment); a blank BRIDGE_URL leaves it idle.
	go cardevents.New(pool, bridge, cfg.Bridge.URL != "").Run(ctx, 15*time.Second)
	// Session opened, turn ended and ended to the bridge; idle without BRIDGE_URL.
	go sessionevents.New(pool, bridge, cfg.Bridge.URL != "").Run(ctx, 15*time.Second)

	// A schedule files a proposal, which a human opens — there is no separate
	// service to reach, so the scheduler always runs.
	scheduleLoop := schedules.NewLoop(scheduleStore, proposalStore)
	scheduleLoop.SetInactive(repoStore.Inactive)
	go scheduleLoop.Run(ctx, 60*time.Second)
	// Same live-refresh wiring repos uses: a dashboard edit takes effect now,
	// not on the next tick.
	scheduleStore.SetOnChange(scheduleLoop.Nudge)

	// core's first gRPC server (docs/adr/0020's Context) — the provisioner
	// pushes pod-lifecycle events here, and every worker pod's sidecar
	// reaches everything else (the old /mcp HTTP surface, and the direct-SQL
	// calls worker/src/db.ts used to make) through this same service.
	// Every call carries the calling session's lease_id, and core checks it
	// against the sessions table (docs/adr/0020 point 1 keeps that check here,
	// where the DB credentials already are). Before this, 9090 authenticated
	// nobody: any pod in the namespace could call it, and every method that
	// names a session took that name from the request body on trust.
	//
	// The STREAM chain is not decoration. This server had only a unary chain,
	// so a unary-only check would leave StreamHumanMessages — the live feed of
	// everything a human types to a session — and ReportPodEvents wide open,
	// while every test still passed.
	if cfg.ProvisionerToken == "" {
		slog.Warn("FLEET_PROVISIONER_TOKEN is unset: the provisioner cannot authenticate to CoreService, so pod events will be rejected")
	}
	// grpcAuth, not `auth`: internal/auth is a PACKAGE imported by this file
	// for the console's OIDC gate below, and a local variable of that name
	// shadows it for the rest of the function. The two arrived in separate PRs
	// that were each green on their own branch and had no textual conflict, so
	// nothing failed until they were on main together — `auth.New` then
	// resolved against this variable and the build broke at the release, not at
	// either PR. Renaming the variable is the fix; do not rename the import.
	grpcAuth := coreserver.NewAuthenticator(sessionStore, cfg.ProvisionerToken)
	grpcServer := grpc.NewServer(
		// errkeys first: every error a CoreService handler or interceptor returns leaves keyed (mountain plan/15 §4).
		// The span is the StatsHandler's, so every interceptor already runs inside it.
		grpc.ChainUnaryInterceptor(errkeys.UnaryServerInterceptor(), coreserver.AccessLogInterceptor, metrics.UnaryInterceptor, grpcAuth.UnaryInterceptor),
		grpc.ChainStreamInterceptor(errkeys.StreamServerInterceptor(), coreserver.StreamAccessLogInterceptor, grpcAuth.StreamInterceptor),
		tr.ServerOption(),
	)
	coreSvc := coreserver.New(activityStore, sessionStore, journalStore, repoStore, provisioner, files, loki)
	coreSvc.SetSpanSink(spanSink)
	// docs/adr/0078 §8: a definition session hands work on through the
	// bridge, with core setting actor, causation, hops and trust.
	coreSvc.SetPublishFunc(func(ctx context.Context, sessionID, definition, typ, subject, text, key string) (string, bool, int32, error) {
		r, err := dispatch.Publish(ctx, pool, bridge, sessionID, definition, typ, subject, text, key)
		return r.ID, r.Trusted, r.Hops, err
	})
	agentfleetv1.RegisterCoreServiceServer(grpcServer, coreSvc)
	grpcLis, err := net.Listen("tcp", ":"+cfg.GRPCPort)
	if err != nil {
		return err
	}
	go func() {
		slog.Info("core gRPC listening", "port", cfg.GRPCPort)
		if err := grpcServer.Serve(grpcLis); err != nil {
			slog.Error("core gRPC server exited", "error", err)
		}
	}()
	defer grpcServer.GracefulStop()

	// /metrics gets its OWN listener, and is deliberately absent from the mux
	// below (docs/adr/0059).
	//
	// It used to live on cfg.Port, whose mux the OIDC gate wraps, and the gate's
	// exempt list did not include it — so every ServiceMonitor scrape got a 401
	// and core's targets went down (#230). The fix is NOT to exempt it: this
	// host's IngressRoute matches on HOST with no path constraint, so an exempt
	// path is a public one, and /metrics carries every target repo name
	// (agentfleet_tasks_current{repo}) and every RPC method served. A port with
	// no IngressRoute in front of it needs no exemption and no credential —
	// which is what the old comment claimed was already true, and wasn't.
	//
	// A failed bind here is FATAL, not a warning. #230's actual damage was that
	// core looked perfectly healthy — console up, gRPC up, no restarts — while
	// producing no metrics at all, so the only signal was an alert about the
	// alerting. A process that cannot serve its own telemetry should say so by
	// dying, not by logging one line and carrying on.
	errCh := make(chan error, 1)
	metricsMux := http.NewServeMux()
	metricsMux.Handle("/metrics", promhttp.Handler())
	metricsServer := &http.Server{Addr: ":" + cfg.MetricsPort, Handler: metricsMux, ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelError)}
	go func() {
		slog.Info("core metrics listening", "port", cfg.MetricsPort)
		if err := metricsServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("metrics server: %w", err)
		}
	}()
	// Close, not Shutdown: a half-delivered scrape is worth nothing, and the
	// drain that matters is httpServer.Shutdown's below.
	defer func() { _ = metricsServer.Close() }()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	dashboardSvc := dashboard.NewServer(sessionStore, proposalStore, activityStore, journalStore, repoStore, provisioner, files, hub, sessions.Caps{MaxLive: cfg.MaxInFlight, MaxDefinition: cfg.MaxDefinitionSessions, MaxExternal: cfg.MaxExternalSessions, MaxPerMember: cfg.MaxSessionsPerMember, MaxStanding: cfg.MaxStandingSessions}, loki, prom, scheduleStore, version, cfg.ClaudeModel)
	dashboardSvc.SetDefinitions(defs)
	dashboardSvc.SetPacks(packStore)
	grantStore := grants.NewStore(pool)
	dashboardSvc.SetGrants(grantStore)
	dashboardSvc.SetRatings(ratings.NewStore(pool))
	dashboardSvc.SetGatewayModels(cfg.GatewayModels)
	dashboardSvc.SetDefinitionModels(defmodels.NewStore(pool))
	dashboardSvc.SetSwitches(switches.NewStore(pool))
	dashboardSvc.SeedInfraWriteGauge(ctx)
	dashboardSvc.SetDecisions(decisionStore)
	// PromptSession warms an idle target through the dashboard server's own
	// warmIfIdle rather than a second copy of it (docs/adr/0041) — that
	// function carries the capacity cap and the proposed/pending gates that
	// stop an unapproved task ever getting a pod, and two implementations
	// of pod dispatch is exactly the drift docs/adr/0020 point 2 exists to
	// prevent.
	coreSvc.SetWarmFunc(dashboardSvc.WarmForAppend)
	// The exit-window re-warm (docs/adr/0070 §6): warm itself puts the new
	// pod's cursor just past the exit result's consumedSeq. WarmForAnswer, so
	// input above it reaches a run that parked as its pod left.
	sessionLoop.SetRewarm(func(ctx context.Context, id string) error {
		_, release, err := dashboardSvc.WarmForAnswer(ctx, id)
		release()
		return err
	})
	// One parking lot, both servers. The dashboard drops "diff this path" in;
	// the sidecar's telemetry call — which lands on coreSvc, not here — is the
	// only channel core has for asking a pod anything, so it is what carries
	// the request out and the answer back.
	fileDiffs := filediff.New()
	// Dictation. Deliberately non-fatal: ukubi-stt is single-replica on a node
	// that reboots for gaming (infra-bootstrap ADR-0044), so a console that
	// refuses to start without it would trade a working feature for a broken
	// deployment. No token configured is the same story — the RPC answers
	// Unavailable and everything else works.
	if cfg.STTToken == "" {
		slog.Info("speech-to-text disabled: STT_TOKEN_FLEET is not set")
	} else if stt, err := sttclient.New(cfg.STTAddr, cfg.STTToken); err != nil {
		slog.Warn("speech-to-text disabled", "addr", cfg.STTAddr, "err", err)
	} else {
		defer func() { _ = stt.Close() }()
		dashboardSvc.SetSTTClient(stt)
		slog.Info("speech-to-text enabled", "addr", cfg.STTAddr)
	}

	dashboardSvc.SetFileDiffStore(fileDiffs)
	coreSvc.SetFileDiffStore(fileDiffs)
	coreSvc.SetGrants(grantStore)
	coreSvc.SetDecisions(decisionStore)
	coreSvc.SetDecisionWait(cfg.DecisionWait)
	// The fleet's only outbound "a session needs you" signal. Without this
	// wire, a session blocked on a permission decision notifies nobody and
	// is findable only by someone already watching the dashboard.
	if dc != nil {
		coreSvc.SetNotifyBlockedFunc(dc.NotifyBlocked)
		sessionLoop.SetAlert(func(ctx context.Context, id, summary string) {
			repo, title := "", ""
			if t, err := sessionStore.Get(ctx, id); err == nil && t != nil {
				repo = t.Repo
				if t.Title != nil {
					title = *t.Title
				}
			}
			if err := dc.NotifyBlocked(ctx, id, repo, title, summary); err != nil {
				slog.Warn("sessions: character alert failed", "sessionId", id, "error", err)
			}
		})
	}
	// The console federates to authentik (infra-bootstrap ADR-0041).
	//
	// FAILS CLOSED, unlike every other optional secret core reads. An unset
	// optional token disables its endpoint; an unset OIDC config must not
	// disable the gate, because the Infisical operator renders a stale or empty
	// Secret often enough that core would then come up completely open and look
	// perfectly healthy. Refusing to start is loud; serving unauthenticated is
	// not. FLEET_AUTH_DISABLED=1 is the explicit local-stack opt-out, so "no
	// auth" is always something someone wrote down.
	var authInterceptors []connect.Interceptor
	var confirmKey []byte // set only with the gate on: the confirm page needs the gate's identity
	memberInterceptors := devInterceptors(cfg.AuthDisabled)
	gate := func(h http.Handler) http.Handler { return h }
	// The constant, not NewAgentServiceHandler(nil): the generated constructor
	// reads method values off its argument and panics on nil.
	agentPath := "/" + agentfleetv1connect.AgentServiceName + "/"
	if cfg.AuthDisabled {
		if err := requireLoopback(cfg); err != nil {
			return err
		}
		slog.Warn("FLEET_AUTH_DISABLED=1: the console is UNAUTHENTICATED. Local stacks only.")
		slog.Warn("FLEET_AUTH_DISABLED=1: AgentService calls run as the dev identity",
			"email", devIdentity.Email, "group", auth.RequiredGroup, "dev_origins", cfg.DevOrigins)
	} else {
		if err := requireOIDC(cfg); err != nil {
			return fmt.Errorf("oidc setup (set FLEET_AUTH_DISABLED=1 for a local stack): %w", err)
		}
		oidcAuth, err := auth.New(ctx, auth.Config{
			IssuerURL:    cfg.OIDCIssuerURL,
			ClientID:     cfg.OIDCClientID,
			ClientSecret: cfg.OIDCClientSecret,
			PublicURL:    cfg.DashboardPublicURL,
			SessionKeys:  cfg.SessionKeys,
			AdmitGroups:  definitions.KnownGroups(),
			AdminOrigins: cfg.AdminOrigins,
		})
		if err != nil {
			return fmt.Errorf("oidc setup (set FLEET_AUTH_DISABLED=1 for a local stack): %w", err)
		}
		mux.HandleFunc("/auth/login", oidcAuth.Login)
		mux.HandleFunc("/auth/callback", oidcAuth.Callback)
		mux.HandleFunc("/auth/logout", oidcAuth.Logout)
		// Backs the console's own "signed in as" chrome. Registered only when
		// the gate is on, so with FLEET_AUTH_DISABLED=1 it 404s and the SPA
		// simply shows nothing — which is honest: there is no identity to show.
		mux.HandleFunc("/auth/me", oidcAuth.Me)
		// One value for both layers today. A service with a wider audience
		// widens the Gate's policy to the union and passes its own here.
		policy := auth.AdminOnly
		authInterceptors = append(authInterceptors, oidcAuth.ConnectInterceptor(policy))
		// Members reach AgentService and nothing else (docs/adr/0066 §2); the
		// service's authz table decides each method from there.
		members := auth.AnyGroup(definitions.KnownGroups())
		memberInterceptors = append(memberInterceptors, oidcAuth.ConnectInterceptor(members))
		gate = oidcAuth.Gate(policy, auth.Route{Prefix: agentPath, Allow: members})
		confirmKey = deriveKey(cfg.SessionKeys, "confirm")
	}
	// CSRF stays alongside the session check and is not redundant: a cookie is
	// attached by the browser to same-origin requests regardless of which page
	// triggered them, and the fleet publishes agent-authored dev servers on
	// same-site siblings of this host. The header plus no CORS on this service
	// is what stops one of those forging a call; the session check is what
	// stops an unauthenticated one. Only AgentService answers CORS, and only
	// for the embed origins (auth.CORS, docs/adr/0068).
	// errkeys.WithInterceptors on every Connect handler: what a handler or an inner interceptor returns leaves keyed.
	dashboardPath, dashboardHandler := agentfleetv1connect.NewDashboardServiceHandler(
		dashboardSvc,
		errkeys.WithInterceptors(connectInterceptors(tr, true, authInterceptors...)...),
	)
	remStore := remediations.NewStore(pool)
	mux.Handle(remediations.Path, remediations.Handler(remStore, cfg.RemediationToken))
	go func() { // a pulled row with no report in 15 min has an unknown outcome: mark it lost and say so
		for t := time.NewTicker(time.Minute); ; {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if ids, err := remStore.SweepLost(ctx, 15*time.Minute); err != nil {
					slog.Error("remediations: sweep failed", "error", err)
				} else if len(ids) > 0 {
					slog.Error("remediations: pulled but never reported, outcome unknown", "ids", ids)
				}
			}
		}
	}()
	mux.Handle(dashboardPath, dashboardHandler)
	// With FLEET_AUTH_DISABLED=1 the identity is devIdentity (above).
	memberInterceptors = connectInterceptors(tr, true,
		append(memberInterceptors, agentsvc.MemberInterceptor(originOf(cfg.DashboardPublicURL), cfg.AdminOrigins, cfg.DevOrigins...))...)
	agentSvc := agentsvc.NewServer(defs, dashboardSvc, sessionStore, activityStore, hub, decisionStore)
	// A standing character's reach (docs/adr/0084 §6): spawns, issues and the responders' cards, each granted per
	// definition. The sweep tells a character when a run it spawned ends.
	coreSvc.SetSpawner(agentSvc)
	coreSvc.SetSpeaker(agentSvc)
	coreSvc.SetMetrics(prom)
	coreSvc.SetIssueFunc(provisioner.CreateIssue)
	coreSvc.SetForgeProse(provisioner)
	go agentSvc.RunSpawnReports(ctx, 15*time.Second)
	go agentSvc.RunBudgets(ctx, time.Minute)
	remSvc := &remediations.Service{Store: remStore}
	agentSvc.SetCardEffects(agentsvc.CardEffects{
		Remediate: remSvc.Select,
		Check:     remSvc.Check,
		OpenPR:    provisioner.OpenPullRequest,
	})
	// The confirm page for a card answer from a surface (docs/adr/0082 §7). Behind the gate, not exempt: it reads
	// the gate's identity, and an unauthenticated visit is sent to login and back. Gate off: not mounted.
	if confirmKey != nil {
		mux.Handle(confirm.Path, confirm.Handler(confirm.Config{
			Fleet: originOf(cfg.DashboardPublicURL), Key: confirmKey, Load: decisionStore.Get, Card: agentsvc.CardOf,
			Answer: agentSvc.ConfirmCard, AdminOrigins: cfg.AdminOrigins, Now: time.Now,
		}))
	}
	// The bridge's dispatcher (docs/adr/0071, 0078 §5): events reach
	// definition threads through agentSvc as client bridge. An alert waits as a proposal.
	if defs != nil {
		dispatcher := dispatch.New(pool, bridge, agentSvc, defs, proposalStore)
		dispatcher.SetCards(decisionStore, activityStore)
		dispatcher.SetCharacters(dashboardSvc.WarmForAppend, "client/"+cfg.Bridge.Username)
		dashboardSvc.SetEventOpener(func(ctx context.Context, p *proposals.Proposal, sub string) (string, error) {
			return dispatch.OpenProposal(ctx, agentSvc, p, sub)
		})
		if cfg.Bridge.URL != "" {
			go dispatcher.Run(ctx)
		}
	}
	_, agentHandler := agentfleetv1connect.NewAgentServiceHandler(agentSvc, errkeys.WithInterceptors(memberInterceptors...))
	mux.Handle(agentPath, agentHandler)

	// :9091, clients (docs/adr/0066 §3): the same handlers, a bearer for the
	// principal, AgentService and nothing else on the socket. No CSRF check:
	// no browser and no cookie reach this port.
	clientMux := http.NewServeMux()
	_, clientHandler := agentfleetv1connect.NewAgentServiceHandler(agentSvc, errkeys.WithInterceptors(
		connectInterceptors(tr, false, agentsvc.ClientInterceptor(definitions.Registered, cfg.TokenEnv))...), connect.WithReadMaxBytes(1<<20))
	clientMux.Handle(agentPath, clientHandler)
	clientServer := &http.Server{Addr: ":" + cfg.ClientPort, Handler: clientMux, ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelError), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	go func() {
		slog.Info("core client API listening", "port", cfg.ClientPort)
		if err := clientServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	defer func() { _ = clientServer.Close() }()
	mux.Handle("/", webui.Handler())
	// The gate wraps the WHOLE mux, with an explicit exempt list inside it,
	// rather than wrapping webui.Handler() alone.
	//
	// Gating one handler makes every route added later public by default until
	// someone remembers — the same shape as this repo's "wire it into EVERY CI
	// path" trap, with a worse failure mode. This way a forgotten route fails
	// closed. It also has to sit outside the SPA handler specifically, because
	// that one serves index.html with a 200 for any unknown path, so a gate
	// underneath it would return the app shell to an unauthenticated request.
	cors := auth.CORS(agentPath, originOf(cfg.DashboardPublicURL), allowedOrigins(slices.Concat(cfg.DevOrigins, cfg.AdminOrigins)))
	httpServer := &http.Server{Addr: net.JoinHostPort(cfg.HTTPHost, cfg.Port), Handler: httpHandler(mux, gate, cors), ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelError)}

	go func() {
		slog.Info("core listening", "port", cfg.Port)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return httpServer.Shutdown(shutdownCtx)
	case err := <-errCh:
		return err
	}
}

// newTracing is core's tracing: exported to endpoint, or ids only without one (telemetry.New("") would mint none).
func newTracing(endpoint string) (*telemetry.Tracing, error) {
	if endpoint == "" {
		return telemetry.WithExporter(nil, "agent-fleet-core"), nil
	}
	return telemetry.New(endpoint, "agent-fleet-core")
}

// connectInterceptors is a Connect handler's chain inside errkeys' fallback, outside in: the call's span
// (otelconnect: the access log needs it for trace_id and Trace-Id), the access log, CSRF for a surface the console
// calls (not :9091: no browser reaches it), metrics, then the surface's own gates. The access log sits outside CSRF so
// a refused call is logged and carries its Trace-Id too.
func connectInterceptors(tr *telemetry.Tracing, csrf bool, gates ...connect.Interceptor) []connect.Interceptor {
	ics := append(tr.Interceptors(), dashboard.NewAccessLogInterceptor())
	if csrf {
		ics = append(ics, dashboard.NewCSRFInterceptor())
	}
	return append(append(ics, metrics.NewConnectInterceptor()), gates...)
}

// originOf is a URL's scheme://host, the form a browser's Origin header takes.
func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// devIdentity is every AgentService caller while the gate is off (FLEET_AUTH_DISABLED=1).
var devIdentity = auth.Identity{Sub: "dev", Email: "dev@localhost", Groups: []string{auth.RequiredGroup}}

// devInterceptors is AgentService's caller identity while the gate is off, and nothing while it is on. AgentService
// has no anonymous mode, so with the gate off every call runs as one fixed admin; without it the decisions API, the
// islands and the game could not be exercised on a local stack at all.
func devInterceptors(authDisabled bool) []connect.Interceptor {
	if !authDisabled {
		return nil
	}
	return []connect.Interceptor{auth.DevInterceptor(devIdentity)}
}

// allowedOrigins is the origins CORS answers: the dev origins (set only with the gate off) and the admin origins.
// nil when there are none.
func allowedOrigins(origins []string) func() []string {
	if len(origins) == 0 {
		return nil
	}
	return func() []string { return origins }
}

// deriveKey is a key for one purpose from the session signing key in use (the first of SessionKeys), so a value
// signed for one use never verifies as another.
func deriveKey(sessionKeys, purpose string) []byte {
	k, _, _ := strings.Cut(sessionKeys, ",")
	m := hmac.New(sha256.New, []byte(strings.TrimSpace(k)))
	m.Write([]byte(purpose))
	return m.Sum(nil)
}

// httpHandler is the outermost composition core serves. FrameDeny sits outside
// the gate so the gate's own 302/401/403 carry it, and applies with
// FLEET_AUTH_DISABLED=1 (identity gate) too (docs/adr/0069). CORS sits
// between them for the same reason: the gate's 401/403 to a surface must carry
// its headers, and a preflight is answered before the gate.
func httpHandler(mux http.Handler, gate, cors func(http.Handler) http.Handler) http.Handler {
	return auth.FrameDeny(cors(gate(mux)))
}

// syncRepos projects the provisioner's FORGE listing plus the overrides into
// repos (docs/adr/0074). No good overrides yet, or a failed listing: nothing
// changes. Off the sessions loop, so a slow forge cannot delay the sweeps.
func syncRepos(ctx context.Context, p *provisionerclient.Client, store *repos.Store, ov *repos.Overrides) {
	overrides, ok := ov.Load()
	if !ok {
		return
	}
	list, err := p.ListGitHubRepos(ctx)
	if status.Code(err) == codes.Unimplemented {
		slog.Debug("repos: provisioner predates ListGitHubRepos (docs/adr/0074)")
		return
	}
	if err != nil {
		slog.Error("repos: list GitHub repos failed, nothing changed", "error", err)
		return
	}
	gh := make([]repos.GitHubRepo, len(list))
	for i, r := range list {
		gh[i] = repos.GitHubRepo{ID: r.GetId(), FullName: r.GetFullName(), Name: r.GetName(), CloneURL: r.GetCloneUrl(), DefaultBranch: r.GetDefaultBranch()}
	}
	if _, err := store.Sync(ctx, gh, overrides); err != nil {
		slog.Error("repos: sync", "error", err)
	}
}

// referenceRepos are the cross-repo docs every role pod reads at /repo-cache/<name>: a role pod mounts the whole
// clone cache read-only (provisioner/internal/k8s.repoCacheMount). The provisioner's prefetch refreshes only caches
// that exist and were used in its window; it never clones one. Syncing them here clones them and keeps them in
// that window. A name with no repos row (ukubi-fleet no collaborator) is skipped with a warning.
var referenceRepos = []string{"ukubi-docs", "mountain"}

// syncReferenceCaches keeps referenceRepos' clone caches fresh. A fetch with nothing new is cheap.
// ponytail: every tick, a slower cadence if the forge minds.
func syncReferenceCaches(ctx context.Context, p *provisionerclient.Client, store *repos.Store) {
	for _, name := range referenceRepos {
		r, err := store.Get(ctx, name)
		if err != nil || r == nil {
			slog.Warn("repos: reference repo has no row, not cached", "repo", name, "error", err)
			continue
		}
		if _, err := p.SyncRepoCache(ctx, r.Name, r.URL); err != nil {
			slog.Error("repos: reference cache", "repo", name, "error", err)
		}
	}
}

// vaultReconciler is provisionerclient.Client's ReconcileVaults.
type vaultReconciler interface {
	ReconcileVaults(ctx context.Context, vaults []*agentfleetv1.VaultSpec) (*agentfleetv1.ReconcileVaultsResponse, error)
}

// reconcileVaults pushes the vault set and returns the joined error state,
// logged only when it differs from prev, like the registry's file errors: a
// missing secret is a standing state, not news every minute. An older
// provisioner (Unimplemented) is a debug line and leaves the state as it was.
func reconcileVaults(ctx context.Context, p vaultReconciler, vaults []*agentfleetv1.VaultSpec, prev string) string {
	resp, err := p.ReconcileVaults(ctx, vaults)
	if status.Code(err) == codes.Unimplemented {
		slog.Debug("definitions: provisioner predates ReconcileVaults (docs/adr/0065)")
		return prev
	}
	var msgs []string
	if err != nil {
		msgs = append(msgs, err.Error())
	}
	for _, r := range resp.GetResults() {
		if r.GetError() != "" {
			msgs = append(msgs, r.GetName()+": "+r.GetError())
		}
	}
	if e := resp.GetPruneError(); e != "" {
		msgs = append(msgs, "prune: "+e)
	}
	joined := strings.Join(msgs, "; ")
	switch {
	case joined == prev:
	case joined != "":
		slog.Error("definitions: vault reconcile", "errors", joined)
	default:
		slog.Info("definitions: vaults match their definitions")
	}
	return joined
}

// threadIdle is how long a standing character's thread may go without an owner message before it closes
// (docs/adr/0084 §4).
const threadIdle = 7 * 24 * time.Hour

// closeIdleThreads closes the threads idle for threadIdle. Each gets the abort entry an owner's close writes, so
// a live pod ends that thread's SDK session, and only then is closed: an append that fails leaves the thread
// open for the next sweep.
func closeIdleThreads(ctx context.Context, sessionStore *sessions.Store, transcr transcript.Store) {
	idle, err := sessionStore.IdleThreads(ctx, threadIdle)
	if err != nil {
		slog.Error("sessions: close idle threads failed", "error", err)
		return
	}
	for _, c := range idle {
		if _, err := transcr.Append(transcript.WithThread(ctx, c.Key), c.SessionID, "human", "closed: idle", "abort", uuid.NewString()); err != nil {
			slog.Error("sessions: idle thread abort entry failed", "sessionId", c.SessionID, "thread", c.Key, "error", err)
			continue
		}
		if _, err := sessionStore.CloseThread(ctx, c.SessionID, c.Key); err != nil {
			slog.Error("sessions: closing an idle thread failed", "sessionId", c.SessionID, "thread", c.Key, "error", err)
		}
	}
}
