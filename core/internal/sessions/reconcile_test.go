//go:build integration

package sessions

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
	"github.com/MohammadBnei/agent-fleet/core/internal/decisions"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
)

// fakeProvisioner stands in for the gRPC client. ListWorkerPods is what
// Kubernetes would answer; the teardown calls just record.
type fakeProvisioner struct {
	livePods    map[string]string
	listErr     error
	sweepErr    error
	tornWorkers []string
	swept       []string
	calls       []string // "teardown:<id>" and "sweep:<id>", in call order
	onList      func()   // runs inside ListWorkerPods: a write landing between the reconcile's two reads
}

func (f *fakeProvisioner) ListWorkerPods(ctx context.Context) (map[string]string, error) {
	if f.onList != nil {
		f.onList()
	}
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.livePods, nil
}

func (f *fakeProvisioner) TearDownWorker(ctx context.Context, id string) error {
	f.tornWorkers = append(f.tornWorkers, id)
	f.calls = append(f.calls, "teardown:"+id)
	return nil
}

func (f *fakeProvisioner) SweepSession(ctx context.Context, id string) error {
	if f.sweepErr != nil {
		return f.sweepErr
	}
	f.swept = append(f.swept, id)
	f.calls = append(f.calls, "sweep:"+id)
	return nil
}

// The self-healing property, and the reason this loop exists at all.
//
// Pod events are pushed, and a push can be dropped — most plausibly while core
// is restarting, which is precisely when a deploy happens. A dropped TERMINATED
// leaves a finished session at RUNNING forever, and that is what the cap
// counts. The heartbeat used to be the backstop; asking Kubernetes is strictly
// better, because it is the thing that actually knows.
func TestReconcilePodPhases_OrphanedRunningRowIsTerminated(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dbtest.NewPool(t))

	// One session whose pod really is up, one whose terminal event was lost.
	alive, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "agent-fleet", Title: "", Description: "alive"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	orphan, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "agent-fleet", Title: "", Description: "orphan"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	for _, id := range []string{alive, orphan} {
		if err := store.SetPodPhase(ctx, id, "POD_PHASE_RUNNING", ""); err != nil {
			t.Fatalf("phase: %v", err)
		}
	}

	before, err := store.CountLivePods(ctx)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if before != 2 {
		t.Fatalf("expected 2 live pods before reconcile, got %d", before)
	}

	fake := &fakeProvisioner{livePods: map[string]string{alive: "Running"}}
	loop := NewLoop(store, fake, time.Minute, time.Minute, time.Hour, 14*24*time.Hour, time.Minute)

	loop.reconcilePodPhases(ctx)

	after, err := store.CountLivePods(ctx)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if after != 1 {
		t.Fatalf("reconcile did not free the orphaned slot: live=%d, want 1", after)
	}

	o, err := store.Get(ctx, orphan)
	if err != nil {
		t.Fatalf("get orphan: %v", err)
	}
	if o.PodPhase == nil || *o.PodPhase != "POD_PHASE_TERMINATED" {
		t.Fatalf("orphan phase = %v, want TERMINATED", o.PodPhase)
	}
	if o.PodMessage == nil || *o.PodMessage == "" {
		t.Error("a reconciled session must say it was reconciled — otherwise a pod that " +
			"vanished looks identical to one that finished normally")
	}

	a, err := store.Get(ctx, alive)
	if err != nil {
		t.Fatalf("get alive: %v", err)
	}
	if a.PodPhase == nil || *a.PodPhase != "POD_PHASE_RUNNING" {
		t.Fatalf("reconcile clobbered a session whose pod is genuinely up: %v", a.PodPhase)
	}
}

// The upward half of the same pass, which nothing else does.
//
// The provisioner reports SCHEDULED when it creates the Job and then only
// CRASHED or TERMINATED when it ends, so without this a healthy session sat at
// SCHEDULED for its whole life — the dashboard showed "SCHEDULED" for a
// session that had been talking to a human for an hour. Found in kind, where
// the pod was plainly Running and the row plainly was not.
func TestReconcilePodPhases_SyncsScheduledUpToRunning(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dbtest.NewPool(t))

	id, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "agent-fleet", Title: "", Description: "phase sync"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := store.SetPodPhase(ctx, id, "POD_PHASE_SCHEDULED", ""); err != nil {
		t.Fatalf("phase: %v", err)
	}

	fake := &fakeProvisioner{livePods: map[string]string{id: "Running"}}
	loop := NewLoop(store, fake, time.Minute, time.Minute, time.Hour, 14*24*time.Hour, time.Minute)
	loop.reconcilePodPhases(ctx)

	s, err := store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if s.PodPhase == nil || *s.PodPhase != "POD_PHASE_RUNNING" {
		t.Fatalf("phase = %v, want RUNNING", s.PodPhase)
	}

	// A Pending pod stays SCHEDULED: rewriting it every 60s is churn, and the
	// two mean the same thing to everything that reads them.
	pendingID, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "agent-fleet", Title: "", Description: "still pending"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := store.SetPodPhase(ctx, pendingID, "POD_PHASE_SCHEDULED", ""); err != nil {
		t.Fatalf("phase: %v", err)
	}
	fake.livePods = map[string]string{pendingID: "Pending"}
	loop.reconcilePodPhases(ctx)

	p, err := store.Get(ctx, pendingID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if p.PodPhase == nil || *p.PodPhase != "POD_PHASE_SCHEDULED" {
		t.Fatalf("a Pending pod should stay SCHEDULED, got %v", p.PodPhase)
	}
}

// The warm race. A session in PROVISIONING/CREATED has no Job yet BY
// DEFINITION — the provisioner reports those phases before the clone, the
// fleet-shared sync and the pod create, which take tens of seconds together —
// so "Kubernetes has no Job" is the expected answer, not an orphan.
//
// Observed live 2026-08-15: this loop ticked 3s after a warm and wrote
// TERMINATED over a session whose pod was seconds from existing. The write
// does not heal, either: TERMINATED is not a live phase, so every later pass
// skips the row and the session shows no pod while its agent runs.
func TestReconcilePodPhases_DoesNotOrphanASessionMidProvision(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dbtest.NewPool(t))

	for _, phase := range []string{"POD_PHASE_PROVISIONING", "POD_PHASE_CREATED"} {
		t.Run(phase, func(t *testing.T) {
			id, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "agent-fleet", Title: "", Description: "warming"})
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			if err := store.SetPodPhase(ctx, id, phase, "creating pod"); err != nil {
				t.Fatalf("phase: %v", err)
			}

			// Kubernetes has nothing yet — the provisioner hasn't created the
			// Job. Exactly the state the real race hit.
			loop := NewLoop(store, &fakeProvisioner{livePods: map[string]string{}}, time.Minute, time.Minute, time.Hour, 14*24*time.Hour, time.Minute)
			loop.reconcilePodPhases(ctx)

			s, err := store.Get(ctx, id)
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			if s.PodPhase == nil || *s.PodPhase != phase {
				got := "<nil>"
				if s.PodPhase != nil {
					got = *s.PodPhase
				}
				t.Fatalf("a session mid-provision was reconciled to %s — its pod does not exist YET, which is not the same as gone", got)
			}
		})
	}
}

// The other half of the same gate, and the bug it shipped as.
//
// Skipping PROVISIONING/CREATED unconditionally meant a warm that died before
// its Job existed left a row at a LIVE phase forever: it held one of the
// MAX_IN_FLIGHT_TASKS slots, WarmIfIdle refused to restart it because the phase
// still read live, and enforceStartupStall tore down a pod that was not there
// and logged the same warning every 60s. Observed live 2026-08-22 on a session
// that had been doing it for 41h.
//
// The pod does not exist YET and the pod is never coming are the same DB row —
// only elapsed time tells them apart.
func TestReconcilePodPhases_StuckProvisioningRowIsTerminatedOnceTheGraceIsUp(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dbtest.NewPool(t))

	for _, phase := range []string{"POD_PHASE_PROVISIONING", "POD_PHASE_CREATED"} {
		t.Run(phase, func(t *testing.T) {
			id, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "agent-fleet", Title: "", Description: "wedged"})
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			if err := store.SetPodPhase(ctx, id, phase, "creating pod"); err != nil {
				t.Fatalf("phase: %v", err)
			}

			before, err := store.CountLivePods(ctx)
			if err != nil {
				t.Fatalf("count: %v", err)
			}

			// startupStall of 0: every pass is already past the grace, which is
			// what a row stuck for 41h looks like without the wait.
			loop := NewLoop(store, &fakeProvisioner{livePods: map[string]string{}}, time.Minute, 0, time.Hour, 14*24*time.Hour, time.Minute)
			loop.reconcilePodPhases(ctx)

			s, err := store.Get(ctx, id)
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			if s.PodPhase == nil || *s.PodPhase != "POD_PHASE_TERMINATED" {
				t.Fatalf("a row wedged at %s past the grace was left alone — nothing else demotes it, "+
					"so it holds a concurrency slot and blocks its own restart forever", phase)
			}
			if IsPodPhaseLive(s.PodPhase) {
				t.Error("phase still reads live: WarmIfIdle returns early on any live phase, " +
					"so the console's restart would still silently do nothing")
			}

			after, err := store.CountLivePods(ctx)
			if err != nil {
				t.Fatalf("count: %v", err)
			}
			if after != before-1 {
				t.Errorf("leaked slot not reclaimed: live went %d -> %d", before, after)
			}
		})
	}
}

// The grace is timed by the loop, not by a column, and this is why.
//
// last_active_at and updated_at are both bumped by TouchActive on EVERY
// transcript append, a human's message included. A human who keeps clicking
// restart on a session that will not start appends a message each time, so a
// column-based grace is reset by the very behaviour it has to survive — the
// row would never be old enough to clear.
func TestReconcilePodPhases_HumanMessagesDoNotResetTheProvisioningGrace(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dbtest.NewPool(t))

	id, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "agent-fleet", Title: "", Description: "poked"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := store.SetPodPhase(ctx, id, "POD_PHASE_PROVISIONING", "creating pod"); err != nil {
		t.Fatalf("phase: %v", err)
	}

	// A REAL grace, and a row whose Job has already been missing for longer
	// than it. A zero stall would pass under the column-based implementation
	// this test exists to forbid, which is the whole point of it.
	loop := NewLoop(store, &fakeProvisioner{livePods: map[string]string{}}, time.Minute, time.Minute, time.Hour, 14*24*time.Hour, time.Minute)
	loop.jobMissingSince[id] = time.Now().Add(-2 * time.Minute)

	// The human gives up waiting and prods it, twice. Each append bumps
	// last_active_at AND updated_at to now, so any grace read off a column is
	// now younger than the stall and the row survives another pass — and the
	// next click resets it again.
	for i := 0; i < 2; i++ {
		if err := store.TouchActive(ctx, id, "human", "message"); err != nil {
			t.Fatalf("touch: %v", err)
		}
	}
	loop.reconcilePodPhases(ctx)

	s, err := store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if s.PodPhase == nil || *s.PodPhase != "POD_PHASE_TERMINATED" {
		t.Fatalf("phase = %v, want TERMINATED — a human message pushed the grace out, "+
			"which is exactly the loop a person hits when they retry a session that will not start", s.PodPhase)
	}
}

// Fresh misses are remembered, not restarted, across passes.
//
// Without this the grace never elapses: each pass would see a first miss and
// wait again, so a row that is genuinely never coming back is skipped forever
// at whatever tick interval the loop runs.
func TestReconcilePodPhases_ProvisioningGraceIsMeasuredAcrossPasses(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dbtest.NewPool(t))

	id, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "agent-fleet", Title: "", Description: "warming"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := store.SetPodPhase(ctx, id, "POD_PHASE_PROVISIONING", "creating pod"); err != nil {
		t.Fatalf("phase: %v", err)
	}

	fake := &fakeProvisioner{livePods: map[string]string{}}
	loop := NewLoop(store, fake, time.Minute, time.Hour, time.Hour, 14*24*time.Hour, time.Minute)

	loop.reconcilePodPhases(ctx)
	first, ok := loop.jobMissingSince[id]
	if !ok {
		t.Fatal("a row whose Job is missing was not clocked, so its grace can never elapse")
	}

	loop.reconcilePodPhases(ctx)
	second, ok := loop.jobMissingSince[id]
	if !ok {
		t.Fatal("the clock was dropped on the second pass — the grace would restart every tick")
	}
	if !second.Equal(first) {
		t.Errorf("clock restarted: %v -> %v", first, second)
	}

	// The pod finally shows up. The clock must go, or a later stretch of
	// missing-Job passes inherits an already-expired grace.
	fake.livePods = map[string]string{id: "Running"}
	loop.reconcilePodPhases(ctx)
	if _, ok := loop.jobMissingSince[id]; ok {
		t.Error("clock survived the pod appearing")
	}
}

// The upward repair must work from a TERMINATED row too, and that is load-
// bearing rather than cosmetic: it is what makes a wrong terminal write
// recoverable, which is what makes the grace above safe to have at all. Before
// it, a row demoted by mistake was skipped by every later pass (TERMINATED is
// not a live phase) and the session showed no pod while its agent ran.
func TestReconcilePodPhases_RepairsUpwardFromATerminalPhase(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dbtest.NewPool(t))

	id, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "agent-fleet", Title: "", Description: "wrongly buried"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := store.SetPodPhase(ctx, id, "POD_PHASE_TERMINATED", "reconciled: no live worker Job"); err != nil {
		t.Fatalf("phase: %v", err)
	}

	fake := &fakeProvisioner{livePods: map[string]string{id: "Running"}}
	loop := NewLoop(store, fake, time.Minute, time.Minute, time.Hour, 14*24*time.Hour, time.Minute)
	loop.reconcilePodPhases(ctx)

	s, err := store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if s.PodPhase == nil || *s.PodPhase != "POD_PHASE_RUNNING" {
		t.Fatalf("phase = %v, want RUNNING — Kubernetes says the pod is up, and a row that "+
			"disagrees downward stays invisible forever unless this pass repairs it", s.PodPhase)
	}
}

// If Kubernetes cannot be reached, the correct action is none. Treating an
// unreadable pod list as "no pods exist" would terminate every live session in
// the fleet on a transient provisioner outage — the loop would do far more
// damage than the drift it exists to repair.
func TestReconcilePodPhases_ListFailureChangesNothing(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dbtest.NewPool(t))

	id, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "agent-fleet", Title: "", Description: "live"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := store.SetPodPhase(ctx, id, "POD_PHASE_RUNNING", ""); err != nil {
		t.Fatalf("phase: %v", err)
	}

	fake := &fakeProvisioner{listErr: errors.New("provisioner unreachable")}
	loop := NewLoop(store, fake, time.Minute, time.Minute, time.Hour, 14*24*time.Hour, time.Minute)

	loop.reconcilePodPhases(ctx)

	s, err := store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if s.PodPhase == nil || *s.PodPhase != "POD_PHASE_RUNNING" {
		t.Fatalf("a failed pod listing terminated a live session: phase=%v", s.PodPhase)
	}
	if len(fake.tornWorkers) != 0 {
		t.Error("a failed pod listing caused teardowns")
	}
}

// A failed sweep must NOT set swept_at. swept_at is what the dashboard reads
// to hide the Warm button, so recording a sweep that did not happen tells a
// human their still-resumable session is gone — and the retry that would have
// fixed it never comes, because the next pass no longer selects the row.
func TestCollectExpired_FailedSweepDoesNotMarkSwept(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)

	id, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "agent-fleet", Title: "", Description: "old"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := store.SetPodPhase(ctx, id, "POD_PHASE_TERMINATED", ""); err != nil {
		t.Fatalf("phase: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE sessions SET created_at = now() - interval '30 days', last_active_at = NULL WHERE id = $1`, id); err != nil {
		t.Fatalf("backdate: %v", err)
	}

	fake := &fakeProvisioner{sweepErr: errors.New("disk busy")}
	loop := NewLoop(store, fake, time.Minute, time.Minute, time.Hour, 14*24*time.Hour, time.Minute)

	loop.collectExpired(ctx)

	s, err := store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if s.SweptAt != nil {
		t.Fatal("a failed sweep marked the session swept — the disk is still there, " +
			"the Warm button is now hidden, and no later pass will retry it")
	}

	// With the provisioner healthy again, the next pass must finish the job.
	fake.sweepErr = nil
	loop.collectExpired(ctx)

	s, err = store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if s.SweptAt == nil {
		t.Fatal("a recovered sweep never completed — the row stays GC-eligible forever")
	}
	if len(fake.swept) != 1 || fake.swept[0] != id {
		t.Errorf("expected one sweep of %s, got %v", id, fake.swept)
	}
}

// The definitions sync rides this loop (docs/adr/0062): no second scheduler.
func TestTick_RunsOnTickHook(t *testing.T) {
	l := NewLoop(NewStore(dbtest.NewPool(t)), &fakeProvisioner{livePods: map[string]string{}}, time.Minute, time.Minute, time.Hour, 24*time.Hour, time.Minute)
	ran := 0
	l.SetOnTick(func(context.Context) { ran++ })
	l.tick(context.Background())
	if ran != 1 {
		t.Fatalf("onTick ran %d times in one tick, want 1", ran)
	}
}

// endRunsFixture is a store with definition d, for single-shot rows.
func endRunsFixture(t *testing.T) (*Store, transcript.Store, func(lifecycle string) string) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)
	tr := transcript.NewPostgresStore(pool, decisions.OnAppend)
	if _, err := pool.Exec(ctx, `INSERT INTO agent_definitions (name, sha, spec, effective, valid) VALUES ('d', 'sha1', '{}', '{}', true)`); err != nil {
		t.Fatal(err)
	}
	return store, tr, func(lifecycle string) string {
		t.Helper()
		id, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "notes", DefinitionName: "d", DefinitionSHA: "sha1",
			Owner: "client:bot", Invoker: "bot", Visibility: "private", Lifecycle: lifecycle})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tr.Append(ctx, id, "human", "go", "discussion", ""); err != nil {
			t.Fatal(err)
		}
		return id
	}
}

// docs/adr/0070 §7: a single-shot run is torn down and then swept on every
// terminal path (final exit result, a clean exit with none, crash, Stop) once
// its pod is gone, after it is archived; a parked run, a run still going, a
// run whose pod is still up after its exit result, a run in the exit window
// (input above the exit result's consumedSeq, re-warmed instead) and a
// resident session keep their pod and PVC.
func TestEndRuns_TearDownThenSweepPerTerminalPath(t *testing.T) {
	ctx := context.Background()
	store, tr, create := endRunsFixture(t)
	// The worker's exit result: it consumed the "go" at seq 0.
	result := func(id string) {
		t.Helper()
		if _, err := tr.Append(ctx, id, "worker", `{"subtype":"success","result_text":"ok","consumedSeq":0,"exit":true}`, "result", ""); err != nil {
			t.Fatal(err)
		}
	}
	exited := func(id string) {
		t.Helper()
		if err := store.SetPodPhase(ctx, id, "POD_PHASE_TERMINATED", ""); err != nil {
			t.Fatal(err)
		}
	}

	final := create("single-shot")
	result(final)
	exited(final)
	// A clean exit with no exit result: ended, NO_RESULT.
	noResult := create("single-shot")
	exited(noResult)
	// A result that is not the pod's last is never final: no exit flag, and
	// no pod exit reported, so the run is still going.
	interim := create("single-shot")
	if _, err := tr.Append(ctx, interim, "worker", `{"subtype":"success","consumedSeq":0}`, "result", ""); err != nil {
		t.Fatal(err)
	}
	// An answer appended while the leaving pod's phase still read live:
	// above its consumedSeq, so the run is re-warmed, not ended.
	window := create("single-shot")
	result(window)
	if _, err := tr.Append(ctx, window, "human", "one more thing", "discussion", ""); err != nil {
		t.Fatal(err)
	}
	exited(window)
	// A peer session's prompt relayed in the same gap is input too: the
	// worker takes in from="session" and counts it in consumedSeq.
	peer := create("single-shot")
	result(peer)
	if _, err := tr.Append(ctx, peer, "session", "from a peer", "discussion", ""); err != nil {
		t.Fatal(err)
	}
	exited(peer)
	crashed := create("single-shot")
	if err := store.SetPodPhase(ctx, crashed, "POD_PHASE_CRASHED", ""); err != nil {
		t.Fatal(err)
	}
	stopped := create("single-shot")
	if err := store.MarkStopRequested(ctx, stopped); err != nil {
		t.Fatal(err)
	}
	parked := create("single-shot")
	if _, err := tr.Append(ctx, parked, "agent", `{"tool":"Bash","input":{"command":"ls"},"nb":1}`, "permission_request", ""); err != nil {
		t.Fatal(err)
	}
	result(parked)
	// A pod that ends with an open decision is parked, not crashed.
	if err := store.SetPodPhase(ctx, parked, "POD_PHASE_CRASHED", ""); err != nil {
		t.Fatal(err)
	}
	running := create("single-shot")
	// An exit result with the pod still up: final only once the pod is gone,
	// and the exit-window check has run.
	livePod := create("single-shot")
	result(livePod)
	if err := store.SetPodPhase(ctx, livePod, "POD_PHASE_RUNNING", ""); err != nil {
		t.Fatal(err)
	}
	// A stop whose pod is still in its stop grace: enforceStopGrace ends it.
	stopping := create("single-shot")
	if err := store.MarkStopRequested(ctx, stopping); err != nil {
		t.Fatal(err)
	}
	if err := store.SetPodPhase(ctx, stopping, "POD_PHASE_RUNNING", ""); err != nil {
		t.Fatal(err)
	}
	resident := create("resident")
	result(resident)

	fake := &fakeProvisioner{}
	loop := NewLoop(store, fake, time.Minute, time.Minute, time.Hour, 14*24*time.Hour, time.Minute)
	var rewarmed []string
	loop.SetRewarm(func(_ context.Context, id string) error {
		rewarmed = append(rewarmed, id)
		return nil
	})
	loop.endRuns(ctx)

	// The window runs' next pods stream from just past the exit result's
	// consumedSeq (0), where the human answer or the relayed peer prompt at
	// seq 2 waits.
	slices.Sort(rewarmed)
	wantRewarm := []string{window, peer}
	slices.Sort(wantRewarm)
	if !slices.Equal(rewarmed, wantRewarm) {
		t.Fatalf("re-warmed %v, want %v", rewarmed, wantRewarm)
	}
	for _, id := range wantRewarm {
		if from, ok, err := store.ExitCursor(ctx, id); err != nil || !ok || from != 1 {
			t.Fatalf("exit cursor of %s = %d %v %v, want 1", id, from, ok, err)
		}
	}
	if _, ok, err := store.ExitCursor(ctx, final); err != nil || ok {
		t.Fatalf("exit cursor of a final run: %v %v, want none", ok, err)
	}
	want := []string{}
	for _, id := range []string{final, noResult, crashed, stopped} {
		want = append(want, "teardown:"+id, "sweep:"+id)
	}
	if !slices.Equal(fake.calls, want) {
		t.Fatalf("calls = %v, want teardown then sweep per ended run %v", fake.calls, want)
	}
	for _, id := range []string{final, noResult, crashed, stopped} {
		s, err := store.Get(ctx, id)
		if err != nil || s.ArchivedAt == nil || s.SweptAt == nil {
			t.Errorf("ended run %s: %+v %v, want archived and swept", id, s, err)
		}
	}
	for _, id := range []string{interim, window, peer, parked, running, livePod, stopping, resident} {
		s, err := store.Get(ctx, id)
		if err != nil || s.ArchivedAt != nil || s.SweptAt != nil {
			t.Errorf("session %s lost its PVC or row: %+v %v", id, s, err)
		}
	}
	if n, err := store.UnfinishedRuns(ctx, "client:bot"); err != nil || n != 2 {
		t.Errorf("unfinished runs = %d %v, want the running and the stopping one", n, err)
	}

	// Ended runs are archived, so the next pass touches nothing.
	fake.calls = nil
	loop.endRuns(ctx)
	if len(fake.calls) != 0 {
		t.Errorf("second pass: %v", fake.calls)
	}
}

// docs/adr/0070 §6 (build order slice 11): a parked run past its
// answerTimeout ends expired and one whose definition moved ends, both
// through §7 (torn down, then swept); a parked run inside its timeout, on a
// current pin, is untouched, and the retention sweep leaves it alone too.
func TestExpireRuns_TimeoutAndMovedPinEndThroughTeardown(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)
	tr := transcript.NewPostgresStore(pool, decisions.OnAppend)
	if _, err := pool.Exec(ctx, `INSERT INTO agent_definitions (name, sha, spec, effective, valid) VALUES
		('d', 'sha1', '{}', '{}', true),
		('short', 'sha1', '{}', '{"limits":{"answerTimeout":"1h"}}', true),
		('m', 'sha1', '{}', '{}', true)`); err != nil {
		t.Fatal(err)
	}
	// park opens a run on def, parks it on a permission waited on for age,
	// and returns it.
	park := func(def string, age time.Duration) string {
		t.Helper()
		id, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "notes", DefinitionName: def, DefinitionSHA: "sha1",
			Owner: "client:bot", Invoker: "bot", Visibility: "private", Lifecycle: "single-shot"})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range [][2]string{{"human", "discussion"}, {"agent", "permission_request"}, {"worker", "result"}} {
			text := map[string]string{"discussion": "go", "permission_request": `{"tool":"Bash","input":{"command":"ls"},"nb":1}`,
				"result": `{"subtype":"success","consumedSeq":0,"exit":true}`}[e[1]]
			if _, err := tr.Append(ctx, id, e[0], text, e[1], ""); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.SetPodPhase(ctx, id, "POD_PHASE_TERMINATED", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE decisions SET created_at = now() - $2::interval WHERE session_id = $1`, id, age.String()); err != nil {
			t.Fatal(err)
		}
		return id
	}
	expired := park("d", 25*time.Hour)  // past the 24h default
	short := park("short", 2*time.Hour) // past its own 1h
	fresh := park("d", 23*time.Hour)    // inside the default
	moved := park("m", time.Minute)     // pinned sha1, current sha2
	shortFresh := park("short", time.Minute)
	// A run on the moved pin with nothing open (the exit window, or still
	// waiting on capacity) is not parked: §6 leaves it alone.
	movedIdle, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "notes", DefinitionName: "m", DefinitionSHA: "sha1",
		Owner: "client:bot", Invoker: "bot", Visibility: "private", Lifecycle: "single-shot"})
	if err != nil {
		t.Fatal(err)
	}

	fake := &fakeProvisioner{}
	loop := NewLoop(store, fake, time.Minute, time.Minute, time.Hour, 14*24*time.Hour, time.Minute)
	loop.SetDefinitionHead(func(name string) (string, bool) {
		return map[string]string{"d": "sha1", "short": "sha1", "m": "sha2"}[name], true
	})
	loop.expireRuns(ctx)
	loop.endRuns(ctx)

	state := func(id string) string {
		t.Helper()
		var s string
		if err := pool.QueryRow(ctx, `SELECT state FROM decisions WHERE session_id = $1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	for id, want := range map[string]string{expired: "expired", short: "expired", moved: "stale"} {
		s, err := store.Get(ctx, id)
		if err != nil || s.ArchivedAt == nil || s.SweptAt == nil {
			t.Errorf("ended run %s: %+v %v, want archived and its PVC swept", id, s, err)
		}
		if got := state(id); got != want {
			t.Errorf("run %s decision %q, want %q", id, got, want)
		}
		if i := slices.Index(fake.calls, "teardown:"+id); i < 0 || i+1 >= len(fake.calls) || fake.calls[i+1] != "sweep:"+id {
			t.Errorf("run %s: calls %v, want teardown then sweep", id, fake.calls)
		}
	}
	for _, id := range []string{fresh, shortFresh} {
		s, err := store.Get(ctx, id)
		if err != nil || s.ArchivedAt != nil || s.SweptAt != nil || state(id) != "open" {
			t.Errorf("parked run %s inside its timeout was touched: %+v %v", id, s, err)
		}
	}
	if ok, err := store.EndMovedRun(ctx, movedIdle); err != nil || ok {
		t.Errorf("EndMovedRun on a run with nothing open: %v %v, want false", ok, err)
	}
	if s, err := store.Get(ctx, movedIdle); err != nil || s.ArchivedAt != nil || s.SweptAt != nil {
		t.Errorf("unparked run %s on a moved pin was ended: %+v %v", movedIdle, s, err)
	}

	// Retention: a parked run untouched for longer than the window keeps
	// its PVC (answerTimeout bounds it); an untouched resident one does not.
	resident, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "notes", Title: "", Description: "old"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetPodPhase(ctx, resident, "POD_PHASE_TERMINATED", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET last_active_at = now() - interval '30 days' WHERE id = ANY($1::uuid[])`,
		[]string{fresh, resident}); err != nil {
		t.Fatal(err)
	}
	fake.swept = nil
	loop.collectExpired(ctx)
	if !slices.Equal(fake.swept, []string{resident}) {
		t.Errorf("retention swept %v, want only the resident session %s (not parked %s)", fake.swept, resident, fresh)
	}
}

// A failed sweep leaves the run archived and unswept for the next tick:
// its disk is still there.
func TestEndRuns_FailedSweepRetries(t *testing.T) {
	ctx := context.Background()
	store, tr, create := endRunsFixture(t)
	id := create("single-shot")
	if _, err := tr.Append(ctx, id, "worker", `{"subtype":"success","consumedSeq":0,"exit":true}`, "result", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.SetPodPhase(ctx, id, "POD_PHASE_TERMINATED", ""); err != nil {
		t.Fatal(err)
	}
	fake := &fakeProvisioner{sweepErr: errors.New("disk busy")}
	loop := NewLoop(store, fake, time.Minute, time.Minute, time.Hour, 14*24*time.Hour, time.Minute)
	loop.endRuns(ctx)
	if s, err := store.Get(ctx, id); err != nil || s.ArchivedAt == nil || s.SweptAt != nil {
		t.Fatalf("a failed sweep: %+v %v, want archived (claimed) and unswept", s, err)
	}
	fake.sweepErr = nil
	loop.endRuns(ctx)
	if s, err := store.Get(ctx, id); err != nil || s.ArchivedAt == nil || s.SweptAt == nil {
		t.Fatalf("the retry never finished the run: %+v %v", s, err)
	}
}

// The ended condition is re-checked when the run is claimed: input that
// lands after ListEndedRuns, or a warm that reserved a pod, keeps the run.
func TestClaimEndedRun_RechecksTheEnd(t *testing.T) {
	ctx := context.Background()
	store, tr, create := endRunsFixture(t)
	answered, warmed := create("single-shot"), create("single-shot")
	for _, id := range []string{answered, warmed} {
		if _, err := tr.Append(ctx, id, "worker", `{"subtype":"success","consumedSeq":0,"exit":true}`, "result", ""); err != nil {
			t.Fatal(err)
		}
		if err := store.SetPodPhase(ctx, id, "POD_PHASE_TERMINATED", ""); err != nil {
			t.Fatal(err)
		}
	}
	ids, err := store.ListEndedRuns(ctx)
	if err != nil || !slices.Contains(ids, answered) || !slices.Contains(ids, warmed) {
		t.Fatalf("listed %v %v", ids, err)
	}
	if _, err := tr.Append(ctx, answered, "human", "one more thing", "discussion", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.SetPodPhase(ctx, warmed, "POD_PHASE_PROVISIONING", ""); err != nil { // what ReserveSlot writes
		t.Fatal(err)
	}
	for _, id := range []string{answered, warmed} {
		if ok, err := store.ClaimEndedRun(ctx, id); err != nil || ok {
			t.Errorf("claimed %s after it moved on: %v %v", id, ok, err)
		}
		if s, err := store.Get(ctx, id); err != nil || s.ArchivedAt != nil {
			t.Errorf("%s archived: %+v %v", id, s, err)
		}
	}
}

// The model-switch race: reconcile reads the rows, the switch (holding the
// send lock reconcile does not take) tears the pod down and writes TERMINATED,
// then reconcile's pod listing still shows the pod. RUNNING must not be
// written over the switch's TERMINATED, or the next message sees a live pod,
// is appended instead of warming, and is lost.
func TestReconcilePodPhases_DoesNotOverwriteAConcurrentTerminated(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dbtest.NewPool(t))

	id, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "agent-fleet", Title: "", Description: "switching"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := store.SetPodPhase(ctx, id, "POD_PHASE_SCHEDULED", ""); err != nil {
		t.Fatalf("phase: %v", err)
	}
	fake := &fakeProvisioner{livePods: map[string]string{id: "Running"}}
	fake.onList = func() {
		if err := store.SetPodPhase(ctx, id, "POD_PHASE_TERMINATED", "stopped for a model switch"); err != nil {
			t.Errorf("switch write: %v", err)
		}
	}
	loop := NewLoop(store, fake, time.Minute, time.Minute, time.Hour, 14*24*time.Hour, time.Minute)
	loop.reconcilePodPhases(ctx)

	s, err := store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if s.PodPhase == nil || *s.PodPhase != "POD_PHASE_TERMINATED" {
		t.Fatalf("phase = %v, want the switch's TERMINATED kept", s.PodPhase)
	}
}
