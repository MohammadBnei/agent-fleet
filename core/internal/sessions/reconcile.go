package sessions

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/MohammadBnei/agent-fleet/core/internal/metrics"
)

// Provisioner is the narrow slice of provisionerclient this package needs, so
// the loops are testable with a hand-written fake and no gRPC connection.
type Provisioner interface {
	ListWorkerPods(ctx context.Context) (map[string]string, error) // sessionID -> phase
	TearDownWorker(ctx context.Context, sessionID string) error
	SweepSession(ctx context.Context, sessionID string) error
}

// Loop replaces core/internal/dispatch. What is gone is the dispatching:
// there is no queue to poll and nothing to claim, because a session's first
// message provisions its pod directly (docs/adr/0048).
//
// What remains is everything that was never really about dispatch — noticing
// that reality has diverged from the database, and reclaiming what nobody is
// using:
//
//   - reconcile: pod_phase vs what Kubernetes actually has
//   - stop grace: a cooperative abort that went unhonored
//   - startup stall: a pod that came up and never said anything
//   - idle timeout: a live pod nobody is talking to
//   - retention GC: disk belonging to sessions nobody has touched in weeks
type Loop struct {
	sessions    *Store
	provisioner Provisioner

	stopGrace    time.Duration
	startupStall time.Duration
	idleTimeout  time.Duration
	retention    time.Duration
	// turnStall is DeriveLiveState's threshold for `stalled`, needed here only
	// to compute the gauge — the sweeps above all key off their own timeouts.
	turnStall time.Duration

	// jobMissingSince records, per session, when this loop FIRST saw a row
	// claiming a pod that Kubernetes does not have. Only reconcilePodPhases
	// touches it, and Run is a single sequential goroutine, so it needs no lock.
	//
	// It exists because no column answers "how long has this row been in this
	// phase". last_active_at and updated_at are both bumped by TouchActive on
	// every transcript append INCLUDING a human's message — and a human poking
	// a session that will not start is the exact behaviour this guard has to
	// survive. Timing it here instead is immune to that: the only thing that
	// resets the clock is Kubernetes producing the pod.
	//
	// Rebuilt each pass, so a row that heals or falls out of the listing drops
	// out on its own. Losing it on a core restart costs one more grace period
	// before a stuck row is cleared, which is why it is not worth a column.
	jobMissingSince map[string]time.Time

	// onTick runs last in every tick (SetOnTick). Run's ticker does not slip
	// for a tick shorter than the interval, so a slow hook delays nothing.
	onTick func(context.Context)

	// rewarm re-warms a run in the exit window (SetRewarm). Atomic: core
	// wires it after Run has started.
	rewarm atomic.Pointer[RewarmFunc]

	// autoResume resumes a crashed session (SetAutoResume). Atomic like rewarm.
	autoResume atomic.Pointer[AutoResumeFunc]

	// release is core's own FLEET_VERSION (SetAutoRoll) and rolled how many rolls each character has had for it:
	// the release roll (docs/adr/0084 A12). In memory only, so a core restart forgets the count — the spacing is
	// not here, it reads the pod's own start (StandingRow.PodStarted).
	release string
	rolled  map[string]rollRecord

	// afterIdle runs inside a wanted roll's first idle check, before its drain: a test lands a message between the
	// two checks with it.
	afterIdle func()

	// alert and alerted serve a character's alerts (standing.go).
	alert   func(ctx context.Context, sessionID, summary string)
	alerted map[string]map[string]bool // session -> alert kind
}

// answerTimeout is how long a run may wait on a decision (docs/adr/0070 §6).
const answerTimeout = 24 * time.Hour

// RewarmFunc warms sessionID (dashboard.Server.WarmIfIdle, whose warm puts
// the new pod's cursor just past the exit result's consumedSeq).
type RewarmFunc func(ctx context.Context, sessionID string) error

// SetRewarm wires the exit-window re-warm in (docs/adr/0070 §6). Unset, no
// run is re-warmed, and one in the window stays open until it is.
func (l *Loop) SetRewarm(f RewarmFunc) { l.rewarm.Store(&f) }

// AutoResumeFunc resumes sessionID after a crash: under its send lock, check the
// auto-resume key for turnSeq, warm, then append the resume message (dashboard.Server.AutoResume).
type AutoResumeFunc func(ctx context.Context, sessionID string, turnSeq int64) error

// SetAutoResume wires the automatic resume in (docs/adr/0048 §2a). Unset, a crashed
// session waits for the console button or a message.
func (l *Loop) SetAutoResume(f AutoResumeFunc) { l.autoResume.Store(&f) }

// resumeCrashed resumes every session ListAutoResume names. An error is logged and never
// fatal; a full fleet refuses the warm and the session is listed again next tick.
func (l *Loop) resumeCrashed(ctx context.Context) {
	f := l.autoResume.Load()
	if f == nil {
		return
	}
	turns, err := l.sessions.ListAutoResume(ctx)
	if err != nil {
		slog.Error("sessions loop: list auto resume failed", "error", err)
		return
	}
	for id, seq := range turns {
		if err := (*f)(ctx, id, seq); err != nil {
			slog.Warn("sessions loop: auto resume failed", "sessionId", id, "turnSeq", seq, "error", err)
			continue
		}
		slog.Info("sessions loop: resumed a crashed session", "sessionId", id, "turnSeq", seq)
	}
}

// SetOnTick adds one more step to the loop's periodic pass, after the
// sessions sweeps: the definitions sync (docs/adr/0062). Call before Run.
func (l *Loop) SetOnTick(f func(context.Context)) { l.onTick = f }

func NewLoop(store *Store, p Provisioner, stopGrace, startupStall, idleTimeout, retention, turnStall time.Duration) *Loop {
	return &Loop{
		sessions:     store,
		provisioner:  p,
		stopGrace:    stopGrace,
		startupStall: startupStall,
		idleTimeout:  idleTimeout,
		retention:    retention,
		turnStall:    turnStall,

		jobMissingSince: map[string]time.Time{},
		rolled:          map[string]rollRecord{},
		alerted:         map[string]map[string]bool{},
	}
}

// Run ticks until ctx is done. One goroutine, sequential passes — there is no
// contention to exploit and a serial loop is one less thing to reason about
// when a pass misbehaves.
func (l *Loop) Run(ctx context.Context, interval time.Duration) {
	slog.Info("sessions loop: started", "interval", interval,
		"stopGrace", l.stopGrace, "startupStall", l.startupStall,
		"idleTimeout", l.idleTimeout, "retention", l.retention)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		l.tick(ctx)
		select {
		case <-ctx.Done():
			slog.Info("sessions loop: stopped")
			return
		case <-ticker.C:
		}
	}
}

func (l *Loop) tick(ctx context.Context) {
	l.reconcilePodPhases(ctx)
	l.resumeCrashed(ctx)
	l.expireRuns(ctx)
	l.endRuns(ctx)
	l.keepStanding(ctx)
	l.enforceStopGrace(ctx)
	l.enforceStartupStall(ctx)
	l.stalledStanding(ctx)
	l.enforceIdleTimeout(ctx)
	l.collectExpired(ctx)
	l.publishLiveStateGauge(ctx)
	if l.onTick != nil {
		l.onTick(ctx)
	}
}

// publishLiveStateGauge is the one fleet fact neither Loki nor
// kube-state-metrics can answer: how many sessions are in each live state
// right now, which is what makes "N sessions blocked for 30m" alertable
// (docs/adr/0047).
//
// It was previously unreachable. CountByRepoLiveState was written, the gauge
// was declared, and nothing called either — so agentfleet_tasks_current has
// been exporting an empty series set. Wired here rather than on its own timer
// because this loop already runs on the cadence the gauge wants, and a second
// ticker over the same table would be two answers that can disagree.
func (l *Loop) publishLiveStateGauge(ctx context.Context) {
	counts, err := l.sessions.CountByRepoLiveState(ctx, l.turnStall)
	if err != nil {
		slog.Error("sessions loop: live-state count failed", "error", err)
		return
	}
	metrics.SetTasksCurrent(counts)
}

// reconcilePodPhases is what replaces the 30-second heartbeat.
//
// Pod events are pushed, and a push can be dropped — most plausibly while
// core is restarting, which is exactly when a deploy is happening. A dropped
// TERMINATED leaves a finished session at pod_phase RUNNING forever, and
// since that is what the concurrency cap counts, five of them wedge the fleet
// with no error anywhere. The heartbeat was the old backstop for that, but it
// only ever proved a timer inside the worker was still firing.
//
// Asking Kubernetes is strictly better: it is the thing that actually knows,
// and it cannot be wrong in the same direction as the pod it describes.
func (l *Loop) reconcilePodPhases(ctx context.Context) {
	// Rows FIRST, pods second, and every write conditional on the phase the
	// row had here. This loop holds no send lock, so a model switch (which
	// tears the pod down and writes TERMINATED under that lock) can land
	// between the two reads. Pods-then-rows read a stale "pod up" next to the
	// fresh TERMINATED and wrote RUNNING over it, so the next message saw a
	// live pod and was appended instead of warming. Rows-then-pods cannot see
	// TERMINATED beside a stale pod, and a switch that lands after the rows
	// read changes the phase, so the conditional write below loses.
	rows, err := l.sessions.List(ctx, 500, "")
	if err != nil {
		slog.Error("sessions loop: list sessions failed", "error", err)
		return
	}

	live, err := l.provisioner.ListWorkerPods(ctx)
	if err != nil {
		slog.Error("sessions loop: list worker pods failed", "error", err)
		return
	}

	now := time.Now()
	stillMissing := make(map[string]time.Time)
	defer func() { l.jobMissingSince = stillMissing }()

	for _, s := range rows {
		if k8sPhase, stillThere := live[s.ID]; stillThere {
			// The pod exists. Reconcile UPWARDS, and do it for EVERY row, not
			// just the ones already at a live phase.
			//
			// Nothing else ever reports RUNNING: the provisioner reports
			// SCHEDULED when it creates the Job and then only CRASHED or
			// TERMINATED when the Job ends. A perfectly healthy session
			// therefore sat at SCHEDULED for its entire life, and the
			// dashboard said "SCHEDULED" for a session that had been talking
			// to a human for an hour. Kubernetes already tells us the real
			// phase in the same call used to detect absence.
			//
			// Running it from a terminal phase too is what makes a wrong
			// TERMINATED write recoverable: a row whose pod turned out to be
			// real is repaired on the next pass instead of staying invisible
			// forever. That is what makes the age gate below safe to have.
			if want := podPhaseFromK8s(k8sPhase); want != "" && (s.PodPhase == nil || *s.PodPhase != want) {
				if _, err := l.sessions.SetPodPhaseIf(ctx, s.ID, s.PodPhase, want, ""); err != nil {
					slog.Error("sessions loop: phase sync failed", "sessionId", s.ID, "error", err)
				}
			}
			continue
		}
		if !IsPodPhaseLive(s.PodPhase) {
			continue
		}
		// PROVISIONING and CREATED mean the provisioner is still mid-call and
		// has NOT created the Job yet — those phases are reported before the
		// clone, the fleet-shared sync and the pod create, which take tens of
		// seconds together. "Kubernetes has no Job" is therefore the expected
		// answer for them for a while, not immediate evidence of an orphan.
		//
		// Without any grace the loop raced every warm it happened to tick
		// during and wrote TERMINATED over a session whose pod was seconds
		// from existing (observed live 2026-08-15, 3s after a warm).
		//
		// But skipping them UNCONDITIONALLY, which is what shipped instead,
		// meant nothing ever demoted a warm that failed before its Job
		// existed. Such a row keeps a live phase forever: it holds one of the
		// MAX_IN_FLIGHT_TASKS slots, WarmIfIdle refuses to restart it because
		// the phase still reads live, and enforceStartupStall tears down a pod
		// that is not there and logs the same warning every 60s — one session
		// did that for 41h (observed live 2026-08-22).
		//
		// So gate on AGE, not on the phase alone — measured by jobMissingSince
		// rather than by a column, for the reason given on that field. The
		// bound is startupStall because that sweep already answers the same
		// question: how long does a pod get before we give up on it.
		//
		// PodPhase is non-nil here: IsPodPhaseLive above returns false for nil.
		if *s.PodPhase == "POD_PHASE_PROVISIONING" || *s.PodPhase == "POD_PHASE_CREATED" {
			firstMissed, seenBefore := l.jobMissingSince[s.ID]
			if !seenBefore {
				firstMissed = now
			}
			// Kept even when the grace HAS elapsed: if the terminal write
			// below fails, the next pass must retry on the next tick rather
			// than start the grace again. A row that is written drops out on
			// its own — its phase is no longer one of these two.
			stillMissing[s.ID] = firstMissed
			if now.Sub(firstMissed) < l.startupStall {
				continue
			}
		}
		// The row claims a live pod; Kubernetes has none. The pod's own
		// terminal event never arrived, or it never got one because the pod
		// was never created.
		slog.Warn("sessions loop: reconciling orphaned pod_phase",
			"sessionId", s.ID, "wasPhase", *s.PodPhase)
		if _, err := l.sessions.SetPodPhaseIf(ctx, s.ID, s.PodPhase, "POD_PHASE_TERMINATED",
			"reconciled: no live worker Job — its terminal event was lost"); err != nil {
			slog.Error("sessions loop: reconcile write failed", "sessionId", s.ID, "error", err)
			continue
		}
	}
}

// podPhaseFromK8s maps a Kubernetes pod phase onto the fleet's own enum.
//
// Only the phases that mean something different from what the row already
// says are mapped. Pending is deliberately absent: a Pending pod is one this
// loop was told about at creation as SCHEDULED, and rewriting SCHEDULED to
// SCHEDULED every 60s is churn. Failed/Succeeded are absent for a different
// reason — the provisioner's own GC reports those with a real message, and
// this loop would overwrite that message with nothing.
func podPhaseFromK8s(phase string) string {
	if phase == "Running" {
		return "POD_PHASE_RUNNING"
	}
	return ""
}

// enforceStopGrace force-tears-down a pod that ignored its cooperative abort.
//
// This is the only thing that can kill a runaway agent, and that is exactly
// why it survives the sweep-deletion elsewhere in docs/adr/0048: a runaway
// keeps appending transcript entries, so last_active_at keeps moving and the
// idle timeout below never fires for it.
func (l *Loop) enforceStopGrace(ctx context.Context) {
	ids, err := l.sessions.ListOverdueStopIDs(ctx, l.stopGrace)
	if err != nil {
		slog.Error("sessions loop: list overdue stops failed", "error", err)
		return
	}
	for _, id := range ids {
		slog.Warn("sessions loop: stop grace expired, forcing teardown", "sessionId", id, "grace", l.stopGrace)
		l.tearDown(ctx, id)
	}
}

// enforceStartupStall catches a pod that came up and never said anything
// (docs/adr/0040). Gated on activity_seen, which ReserveSlot resets per pod —
// see the comment there for why it cannot be derived from the transcript.
func (l *Loop) enforceStartupStall(ctx context.Context) {
	ids, err := l.sessions.ListStartupStalledIDs(ctx, l.startupStall)
	if err != nil {
		slog.Error("sessions loop: list startup-stalled failed", "error", err)
		return
	}
	for _, id := range ids {
		slog.Warn("sessions loop: pod never reported activity, tearing down", "sessionId", id, "after", l.startupStall)
		// Recorded so the dashboard can say why, rather than showing a
		// session that silently lost its pod.
		if err := l.sessions.SetLastError(ctx, id,
			"pod started but never produced any output — torn down by the startup-stall guard"); err != nil {
			slog.Warn("sessions loop: set last error failed", "sessionId", id, "error", err)
		}
		l.tearDown(ctx, id)
	}
}

// enforceIdleTimeout reclaims a live pod nobody is talking to. The session
// itself survives — its directory and SDK state are untouched, so warming it
// again resumes exactly where it left off. A definition session idles out at
// its own limits.timeout instead of l.idleTimeout (docs/adr/0065).
func (l *Loop) enforceIdleTimeout(ctx context.Context) {
	ids, err := l.sessions.ListIdleSessionIDs(ctx, l.idleTimeout)
	if err != nil {
		slog.Error("sessions loop: list idle failed", "error", err)
		return
	}
	for _, id := range ids {
		slog.Info("sessions loop: idle timeout, tearing down pod", "sessionId", id, "default", l.idleTimeout)
		l.tearDown(ctx, id)
	}
}

// collectExpired reclaims the disk of sessions nobody has touched in the
// retention window: the working directory and the per-session SDK state.
//
// The row and its transcript survive — a swept session is readable history,
// just not resumable. Only an explicit human delete removes those, because
// the transcript is the only record of a session that produced no PR.
//
// core is the single writer of swept_at, which is what lets the dashboard
// trust it enough to hide the Warm button. Under the old design that claim
// would have been false: the provisioner's own branch sweep deleted worktrees
// on an independent ticker without telling anyone, so a session could lose
// its disk with nothing recording the fact.
func (l *Loop) collectExpired(ctx context.Context) {
	ids, err := l.sessions.ListRetentionExpired(ctx, l.retention)
	if err != nil {
		slog.Error("sessions loop: list retention-expired failed", "error", err)
		return
	}
	for _, id := range ids {
		// No repo lookup before the sweep any more: both things being deleted
		// — the working-tree PVC and the SDK state directory — are keyed by
		// session alone, and there is no branch left for the fleet to consider
		// deleting alongside them (docs/adr/0048 §5).
		if err := l.provisioner.SweepSession(ctx, id); err != nil {
			// Do NOT mark swept — the disk is still there. Retrying next tick
			// is correct; recording a sweep that did not happen would tell
			// the dashboard a resumable session is gone.
			slog.Error("sessions loop: sweep failed", "sessionId", id, "error", err)
			continue
		}
		if err := l.sessions.MarkSwept(ctx, id); err != nil {
			slog.Error("sessions loop: mark swept failed", "sessionId", id, "error", err)
			continue
		}
		slog.Info("sessions loop: swept session disk", "sessionId", id, "after", l.retention)
	}
}

// endRuns cleans up every single-shot run that ended (docs/adr/0070 §7):
// the row is claimed (archived, re-checking that it still ended and has no
// live pod, so no warm can start one under the sweep), then the pod and its
// vault token are torn down (TearDownSession), then the PVC is swept
// (SweepSession). The transcript stays, so WaitForResult and the console
// still read the run. A step that fails leaves the run archived and unswept,
// and the next tick retries it; tearing down or sweeping what is gone is a
// no-op.
//
// First, a run in the exit window (docs/adr/0070 §6: input above its exit
// result's consumedSeq, appended while pod_phase still read live) that no
// sender has warmed since is re-warmed; warm puts the new pod's cursor just
// past that consumedSeq, so the input reaches it. The finality rule judges
// only runs that check leaves: endedRun excludes every run it lists.
//
// ponytail: up to one tick (60 s) after the pod exits, not at once; a
// pod-event hook is the upgrade if that latency shows.
func (l *Loop) endRuns(ctx context.Context) {
	if f := l.rewarm.Load(); f != nil {
		runs, err := l.sessions.ListRewarmRuns(ctx)
		if err != nil {
			slog.Error("sessions loop: list rewarm runs failed", "error", err)
		}
		for _, id := range runs {
			if err := (*f)(ctx, id); err != nil {
				slog.Warn("sessions loop: exit-window re-warm failed", "sessionId", id, "error", err)
				continue
			}
			slog.Info("sessions loop: re-warmed a run for input above its exit result", "sessionId", id)
		}
	}
	ids, err := l.sessions.ListEndedRuns(ctx)
	if err != nil {
		slog.Error("sessions loop: list ended runs failed", "error", err)
		return
	}
	for _, id := range ids {
		if ok, err := l.sessions.ClaimEndedRun(ctx, id); err != nil || !ok {
			if err != nil {
				slog.Warn("sessions loop: claiming ended run failed", "sessionId", id, "error", err)
			}
			continue
		}
		// Not tearDown, which swallows the error: a pod that may still run
		// must not lose its disk under it.
		if err := l.provisioner.TearDownWorker(ctx, id); err != nil {
			slog.Warn("sessions loop: ended run teardown failed", "sessionId", id, "error", err)
			continue
		}
		if err := l.sessions.ClearLease(ctx, id); err != nil {
			slog.Warn("sessions loop: ended run clearing lease failed", "sessionId", id, "error", err)
		}
		if err := l.provisioner.SweepSession(ctx, id); err != nil {
			slog.Error("sessions loop: ended run sweep failed", "sessionId", id, "error", err)
			continue
		}
		if err := l.sessions.MarkSwept(ctx, id); err != nil {
			continue // logged by MarkSwept
		}
		slog.Info("sessions loop: ended run archived, torn down and swept", "sessionId", id)
	}
}

// expireRuns ends the single-shot runs that can no longer finish
// (docs/adr/0070 §6), just before endRuns, which then tears each down and
// sweeps it (§7) in the same tick. A run with a question, permission or plan
// open past answerTimeout (24h, at most the retention window) ends expired.
// One with nothing open is not parked and is left alone. Nothing is answered
// for anyone.
func (l *Loop) expireRuns(ctx context.Context) {
	runs, err := l.sessions.ListIdleRuns(ctx)
	if err != nil {
		slog.Error("sessions loop: list idle runs failed", "error", err)
		return
	}
	for _, r := range runs {
		timeout := answerTimeout
		// The retention sweep skips parked runs, so this is what keeps one
		// inside the retention window (the loader's 5d cap already does
		// under the deployed 6d).
		if l.retention > 0 {
			timeout = min(timeout, l.retention)
		}
		if r.OpenFor != nil && *r.OpenFor > timeout {
			if ok, err := l.sessions.ExpireRun(ctx, r.ID, timeout); err != nil {
				slog.Warn("sessions loop: expiring run failed", "sessionId", r.ID, "error", err)
			} else if ok {
				slog.Info("sessions loop: run expired waiting on a decision", "sessionId", r.ID, "answerTimeout", timeout)
			}
			continue
		}
	}
}

// tearDown removes a session's pod. Best-effort and logged rather than
// propagated: TearDownSession's contract is that tearing down something
// already gone is a correct no-op, so a failure here means a transient
// provisioner problem the next tick retries.
//
// It used to tear down two things — the worker pod and the session's e2e
// sandbox. There is one pod now (docs/adr/0048 §6), and whatever it published
// via expose() is removed by the provisioner alongside the Job.
func (l *Loop) tearDown(ctx context.Context, id string) {
	if err := l.provisioner.TearDownWorker(ctx, id); err != nil {
		slog.Warn("sessions loop: teardown failed", "sessionId", id, "error", err)
	}
	// Revoke the pod's CoreService credential. ReserveSlot rotates lease_id on
	// the NEXT warm, so without this a deleted pod keeps a working credential
	// for as long as the session then sits idle — which is most of the time,
	// and unbounded for a session nobody warms again. Clearing here is what
	// makes the lease revocable rather than merely rotating.
	//
	// Ordered after the teardown and best-effort for the same reason the
	// teardown is: the pod is going away regardless, and the next tick retries.
	if err := l.sessions.ClearLease(ctx, id); err != nil {
		slog.Warn("sessions loop: clearing lease failed", "sessionId", id, "error", err)
	}
}
