//go:build integration

package sessions

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func crash(t *testing.T, pool *pgxpool.Pool, id string, seq int64, age string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO transcript (session_id, seq, "from", text, type, idempotency_key, thread_key, created_at)
		VALUES ($1, $2, 'fleet', $3, 'system', gen_random_uuid()::text, 'main', now() - $4::interval)`, id, seq, CrashEntry("OOMKilled"), age); err != nil {
		t.Fatal(err)
	}
}

func due(t *testing.T, store *Store, id string) bool {
	t.Helper()
	ids, err := store.ListRewarmStanding(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return slices.Contains(ids, id)
}

func setRestart(t *testing.T, pool *pgxpool.Pool, id, ago string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `UPDATE sessions SET restart_after = now() - $2::interval WHERE id = $1`, id, ago); err != nil {
		t.Fatal(err)
	}
}

// A character with no pod is warmed again (NULL restart_after is due); a live, stopped or crash-looping one is not,
// and the back-off doubles per crash entry of the last hour (docs/adr/0084 §3).
func TestListRewarmStanding_DueBackoffAndThreeCrashes(t *testing.T) {
	ctx := context.Background()
	store, pool, id := newCharacter(t)
	if !due(t, store, id) {
		t.Fatal("a started character with no pod and a NULL restart_after is due")
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET pod_phase = 'POD_PHASE_RUNNING' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if due(t, store, id) {
		t.Fatal("a character with a live pod is not due")
	}
	// Every terminal path stamps restart_after.
	for _, phase := range []string{"POD_PHASE_TERMINATED", "POD_PHASE_CRASHED"} {
		if _, err := pool.Exec(ctx, `UPDATE sessions SET restart_after = NULL WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		if err := store.SetPodPhase(ctx, id, phase, "gone"); err != nil {
			t.Fatal(err)
		}
		var stamped bool
		if err := pool.QueryRow(ctx, `SELECT restart_after IS NOT NULL FROM sessions WHERE id = $1`, id).Scan(&stamped); err != nil || !stamped {
			t.Fatalf("%s left restart_after unset (%v)", phase, err)
		}
	}
	// No crash entry: no back-off. One: 10s. Two: 20s.
	setRestart(t, pool, id, "1 second")
	if !due(t, store, id) {
		t.Fatal("no crash entries, no back-off")
	}
	crash(t, pool, id, 1, "1 minute")
	setRestart(t, pool, id, "5 seconds")
	if due(t, store, id) {
		t.Fatal("one crash entry: 10s back-off not over")
	}
	setRestart(t, pool, id, "11 seconds")
	if !due(t, store, id) {
		t.Fatal("one crash entry: 10s back-off over")
	}
	crash(t, pool, id, 2, "1 minute")
	if due(t, store, id) {
		t.Fatal("two crash entries: 11s is inside the doubled 20s back-off")
	}
	setRestart(t, pool, id, "21 seconds")
	if !due(t, store, id) {
		t.Fatal("two crash entries: 20s back-off over")
	}
	// An entry older than the hour does not count; the third inside it stops the re-warm.
	crash(t, pool, id, 3, "2 hours")
	if !due(t, store, id) {
		t.Fatal("a crash entry from two hours ago counted")
	}
	crash(t, pool, id, 4, "1 minute")
	setRestart(t, pool, id, "1 day")
	if due(t, store, id) {
		t.Fatal("the third crash in an hour must stop the re-warm")
	}
	if n, err := store.CrashesInWindow(ctx, id); err != nil || n != 3 {
		t.Fatalf("crashes in window = %d, %v; want 3", n, err)
	}
}

// Stop excludes the row from the re-warm and clears its clock; Start makes it due again.
func TestListRewarmStanding_StoppedIsNeverListed(t *testing.T) {
	ctx := context.Background()
	store, pool, id := newCharacter(t)
	setRestart(t, pool, id, "1 hour")
	if ok, err := store.MarkStandingStopped(ctx, id); err != nil || !ok {
		t.Fatalf("stop: %v %v", ok, err)
	}
	var cleared bool
	if err := pool.QueryRow(ctx, `SELECT restart_after IS NULL FROM sessions WHERE id = $1`, id).Scan(&cleared); err != nil || !cleared {
		t.Fatalf("Stop must clear restart_after (%v)", err)
	}
	if due(t, store, id) {
		t.Fatal("a stopped character was listed for re-warm")
	}
	if ok, err := store.RestartStanding(ctx, id, "sha-a", "root", "", nil, "", "", ""); err != nil || !ok {
		t.Fatalf("start: %v %v", ok, err)
	}
	if !due(t, store, id) {
		t.Fatal("a started character is due")
	}
	// A single-shot row is not this selector's.
	other := newRoleSession(t, store)
	if slices.Contains(mustList(t, store), other) {
		t.Fatal("a non-standing row was listed")
	}
}

func mustList(t *testing.T, store *Store) []string {
	t.Helper()
	ids, err := store.ListRewarmStanding(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// A character is exempt from the idle and stop-grace sweeps, but not from the owner's Stop; a startup stall is
// listed for an alert instead of a teardown (docs/adr/0084 §3).
func TestSweeps_SkipStandingRows(t *testing.T) {
	ctx := context.Background()
	store, pool, id := newCharacter(t)
	if _, err := pool.Exec(ctx, `UPDATE sessions SET pod_phase = 'POD_PHASE_RUNNING', last_active_at = now() - interval '30 days',
		updated_at = now() - interval '1 hour', activity_seen = false, stop_requested_at = now() - interval '1 hour' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if ids, err := store.ListIdleSessionIDs(ctx, time.Minute); err != nil || slices.Contains(ids, id) {
		t.Fatalf("idle sweep took a character: %v %v", ids, err)
	}
	if ids, err := store.ListOverdueStopIDs(ctx, time.Minute); err != nil || slices.Contains(ids, id) {
		t.Fatalf("stop-grace sweep took a running character: %v %v", ids, err)
	}
	if ids, err := store.ListStartupStalledIDs(ctx, time.Minute); err != nil || slices.Contains(ids, id) {
		t.Fatalf("startup-stall teardown took a character: %v %v", ids, err)
	}
	if ids, err := store.ListStalledStandingIDs(ctx, time.Minute); err != nil || !slices.Contains(ids, id) {
		t.Fatalf("a stalled character must be listed for an alert: %v %v", ids, err)
	}
	// The owner's Stop still ends the pod after its grace.
	if _, err := pool.Exec(ctx, `UPDATE sessions SET stopped_at = now() WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if ids, err := store.ListOverdueStopIDs(ctx, time.Minute); err != nil || !slices.Contains(ids, id) {
		t.Fatalf("a stopped character's grace-period teardown is gone: %v %v", ids, err)
	}
	// An ordinary session is still swept.
	plain := newRoleSession(t, store)
	if _, err := pool.Exec(ctx, `UPDATE sessions SET pod_phase = 'POD_PHASE_RUNNING', last_active_at = now() - interval '30 days' WHERE id = $1`, plain); err != nil {
		t.Fatal(err)
	}
	if ids, err := store.ListIdleSessionIDs(ctx, time.Minute); err != nil || !slices.Contains(ids, plain) {
		t.Fatalf("an ordinary idle session must still be swept: %v %v", ids, err)
	}
}

func TestRunningThreads(t *testing.T) {
	ctx := context.Background()
	store, pool, id := newCharacter(t)
	openThread(t, pool, id, "busy", 0)
	openThread(t, pool, id, "quiet", 0)
	put(t, pool, id, 1, "busy", "human", "discussion", "go")
	put(t, pool, id, 2, "busy", "agent", "assistant", "working")
	put(t, pool, id, 3, "quiet", "human", "discussion", "hi")
	got, err := store.RunningThreads(ctx, id)
	if err != nil || len(got) != 1 || got[0] != "busy" {
		t.Fatalf("running = %v, %v; want [busy]", got, err)
	}
	// RunningThreads reads; it never moves a crash counter.
	var n int
	if err := pool.QueryRow(ctx, `SELECT crashes FROM session_threads WHERE session_id = $1 AND thread_key = 'busy'`, id).Scan(&n); err != nil || n != 0 {
		t.Fatalf("crashes = %d (%v)", n, err)
	}
}

type pinFixture struct {
	store *Store
	pool  *pgxpool.Pool
	id    string
	fake  *fakeProvisioner
	loop  *Loop
	alert []string
	warm  []string
}

func newPinFixture(t *testing.T) *pinFixture {
	t.Helper()
	store, pool, id := newCharacter(t)
	f := &pinFixture{store: store, pool: pool, id: id, fake: &fakeProvisioner{livePods: map[string]string{}}}
	f.loop = NewLoop(store, f.fake, time.Minute, time.Minute, time.Hour, time.Hour, time.Minute)
	f.loop.SetAlert(func(_ context.Context, _ string, summary string) { f.alert = append(f.alert, summary) })
	f.loop.SetRewarm(func(_ context.Context, id string) error { f.warm = append(f.warm, id); return nil })
	// Every roll drains before it tears down, and each roll test checks that at the teardown itself.
	f.fake.onTearDown = func(string) { f.assertDraining(t) }
	return f
}

// live is a pod that is up and settled: the character has been quiet well past RollQuiet.
func (f *pinFixture) live(t *testing.T) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), `UPDATE sessions SET pod_phase = 'POD_PHASE_RUNNING',
		last_active_at = now() - interval '1 hour' WHERE id = $1`, f.id); err != nil {
		t.Fatal(err)
	}
}

// started stamps the live pod's own clock, as SetPodImages does when the provisioner creates it.
func (f *pinFixture) started(t *testing.T, ago string) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), `UPDATE sessions SET pod_started_at = now() - $2::interval WHERE id = $1`, f.id, ago); err != nil {
		t.Fatal(err)
	}
}

// second starts another character on the same store: live, built by v1 and quiet, so it is stale as well.
func (f *pinFixture) second(t *testing.T) string {
	t.Helper()
	id, err := f.store.Create(context.Background(), CreateParams{TrustSet: "BC", Repo: "dream-analyst",
		PermissionMode: "default", Role: "dev", AgentSpec: []byte("{}"), AgentSpecSHA: "sha-a", Character: "b",
		Owner: "client:standing:b", Visibility: "private", Lifecycle: Standing, Invoker: "standing:b",
		ThreadKey: "main", StartedBy: "root"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(context.Background(), `UPDATE sessions SET pod_phase = 'POD_PHASE_RUNNING',
		fleet_version = 'v1', last_active_at = now() - interval '1 hour' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	return id
}

// assertDraining runs inside a teardown: the roll stops intake before it deletes the Job.
func (f *pinFixture) assertDraining(t *testing.T) {
	t.Helper()
	if !f.draining(t) {
		t.Error("the character was not draining when its pod was torn down")
	}
}

// release stamps the release that built the character's live pod, as SetPodImages does.
func (f *pinFixture) release(t *testing.T, v string) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), `UPDATE sessions SET fleet_version = $2 WHERE id = $1`, f.id, v); err != nil {
		t.Fatal(err)
	}
}

func (f *pinFixture) phase(t *testing.T) string {
	t.Helper()
	var p string
	if err := f.pool.QueryRow(context.Background(), `SELECT COALESCE(pod_phase, '') FROM sessions WHERE id = $1`, f.id).Scan(&p); err != nil {
		t.Fatal(err)
	}
	return p
}

func (f *pinFixture) draining(t *testing.T) bool {
	t.Helper()
	d, err := f.store.Draining(context.Background(), f.id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// newRollFixture is a live character built by v1, with auto-roll on to v2 and a second thread open.
func newRollFixture(t *testing.T) *pinFixture {
	t.Helper()
	f := newPinFixture(t)
	f.live(t)
	f.release(t, "v1")
	f.loop.SetAutoRoll("v2")
	openThread(t, f.pool, f.id, "main2", 0)
	return f
}

// A failed warm stamps the clock, and a startup stall alerts once and tears nothing down.
func TestKeepStanding_FailedWarmDefersAndAStallAlertsOnce(t *testing.T) {
	ctx := context.Background()
	f := newPinFixture(t)
	f.loop.SetRewarm(func(context.Context, string) error { return context.DeadlineExceeded })
	f.loop.keepStanding(ctx)
	var stamped bool
	if err := f.pool.QueryRow(ctx, `SELECT restart_after IS NOT NULL FROM sessions WHERE id = $1`, f.id).Scan(&stamped); err != nil || !stamped {
		t.Fatalf("a failed warm left restart_after unset (%v)", err)
	}
	f.live(t)
	if _, err := f.pool.Exec(ctx, `UPDATE sessions SET activity_seen = false, updated_at = now() - interval '1 hour' WHERE id = $1`, f.id); err != nil {
		t.Fatal(err)
	}
	f.loop.enforceStartupStall(ctx)
	f.loop.stalledStanding(ctx)
	f.loop.stalledStanding(ctx)
	if len(f.fake.tornWorkers) != 0 || len(f.alert) != 1 {
		t.Fatalf("stall: torn %v alerts %v", f.fake.tornWorkers, f.alert)
	}
}

// The stall alert fires once over several full ticks: a healthy pin must not wipe its memory (docs/adr/0084 §3).
func TestKeepStanding_AStallAlertsOnceAcrossTicks(t *testing.T) {
	ctx := context.Background()
	f := newPinFixture(t)
	f.live(t)
	if _, err := f.pool.Exec(ctx, `UPDATE sessions SET activity_seen = false, updated_at = now() - interval '1 hour' WHERE id = $1`, f.id); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		f.loop.keepStanding(ctx)
		f.loop.stalledStanding(ctx)
	}
	if len(f.alert) != 1 {
		t.Fatalf("a stall alerted %d times over four ticks: %v", len(f.alert), f.alert)
	}
	// Output arrives, then a new stall: it alerts again.
	if _, err := f.pool.Exec(ctx, `UPDATE sessions SET activity_seen = true WHERE id = $1`, f.id); err != nil {
		t.Fatal(err)
	}
	f.loop.stalledStanding(ctx)
	if _, err := f.pool.Exec(ctx, `UPDATE sessions SET activity_seen = false WHERE id = $1`, f.id); err != nil {
		t.Fatal(err)
	}
	f.loop.stalledStanding(ctx)
	if len(f.alert) != 2 {
		t.Fatalf("a second stall must alert: %v", f.alert)
	}
}

// A failed warm backs the re-warm off like a crash does.
func TestKeepStanding_FailedWarmsBackOff(t *testing.T) {
	ctx := context.Background()
	f := newPinFixture(t)
	var warms int
	f.loop.SetRewarm(func(context.Context, string) error { warms++; return context.DeadlineExceeded })
	f.loop.keepStanding(ctx)
	f.loop.keepStanding(ctx) // the same instant: backed off, not retried
	if warms != 1 {
		t.Fatalf("a failed warm was retried at once: %d warms", warms)
	}
	setRestart(t, f.pool, f.id, "11 seconds") // past the first back-off (10s), not the second (20s)
	if !due(t, f.store, f.id) {
		t.Fatal("one failure: due after 10s")
	}
	f.loop.keepStanding(ctx)
	setRestart(t, f.pool, f.id, "11 seconds")
	if due(t, f.store, f.id) {
		t.Fatal("two failures: the back-off doubled to 20s")
	}
}

// ADR-0084 §3 as built: the three-crash stop holds for an hour, then the character is listed again.
func TestListRewarmStanding_TheStopLapsesWhenTheCrashesAgeOut(t *testing.T) {
	store, pool, id := newCharacter(t)
	for i, age := range []string{"1 minute", "2 minutes", "3 minutes"} {
		crash(t, pool, id, int64(10+i), age)
	}
	setRestart(t, pool, id, "1 day")
	if due(t, store, id) {
		t.Fatal("three crashes in the hour must stop the re-warm")
	}
	if _, err := pool.Exec(context.Background(), `UPDATE transcript SET created_at = now() - interval '2 hours' WHERE session_id = $1 AND "from" = 'fleet'`, id); err != nil {
		t.Fatal(err)
	}
	if !due(t, store, id) {
		t.Fatal("crashes older than the window no longer stop the re-warm")
	}
}

// SetPodImages, written when the pod is created, starts the pod's token-cap clock.
func TestSetPodImages_StampsPodStart(t *testing.T) {
	ctx := context.Background()
	store, pool, id := newCharacter(t)
	if err := store.SetPodImages(ctx, id, "w", "s", "v"); err != nil {
		t.Fatal(err)
	}
	var fresh bool
	if err := pool.QueryRow(ctx, `SELECT pod_started_at > now() - interval '1 minute' FROM sessions WHERE id = $1`, id).Scan(&fresh); err != nil || !fresh {
		t.Fatalf("pod_started_at not stamped: %v %v", fresh, err)
	}
}

// ADR-0084 A12: an idle character whose live pod was built by another release is replaced, and the same tick warms
// the new pod (keepStanding reads the re-warm list after the roll).
func TestRollStanding_StaleIdleRollsAndWarmsOnTheSameTick(t *testing.T) {
	ctx := context.Background()
	f := newRollFixture(t)
	var atWarm string
	f.loop.SetRewarm(func(ctx context.Context, id string) error {
		f.warm = append(f.warm, id)
		atWarm = f.phase(t)
		return nil
	})
	f.loop.keepStanding(ctx)
	if !slices.Equal(f.fake.tornWorkers, []string{f.id}) || !slices.Equal(f.warm, []string{f.id}) {
		t.Fatalf("torn %v warm %v; want the character rolled and warmed on the same tick", f.fake.tornWorkers, f.warm)
	}
	if f.draining(t) {
		t.Fatal("a rolled character was left draining")
	}
	if atWarm != "POD_PHASE_TERMINATED" {
		t.Fatalf("the warm saw phase %q; want the row terminated before it", atWarm)
	}
}

// The provisioner deploys on its own pin, so it still builds pods of the older release: nothing rolls a pod younger
// than RollSpacing — a clock the pod carries itself, so a core restart does not shorten it — and at most MaxRolls
// per character per release.
func TestRollStanding_SpacedAndAtMostMaxRolls(t *testing.T) {
	ctx := context.Background()
	f := newRollFixture(t)
	f.loop.keepStanding(ctx)
	if len(f.fake.tornWorkers) != 1 {
		t.Fatalf("a stale idle character was not rolled: %v", f.fake.tornWorkers)
	}
	// The new pod is up and young: the count in memory would allow the roll, the pod's own clock does not.
	f.live(t)
	f.started(t, "1 minute")
	f.loop.keepStanding(ctx)
	if len(f.fake.tornWorkers) != 1 {
		t.Fatalf("rolled a pod younger than the spacing: %v", f.fake.tornWorkers)
	}
	for want := 2; want <= MaxRolls; want++ {
		f.live(t)
		f.started(t, "11 minutes")
		f.loop.keepStanding(ctx)
		if len(f.fake.tornWorkers) != want {
			t.Fatalf("roll %d past the spacing: torn %d", want, len(f.fake.tornWorkers))
		}
	}
	f.live(t)
	f.started(t, "11 minutes")
	f.loop.keepStanding(ctx)
	if len(f.fake.tornWorkers) != MaxRolls {
		t.Fatalf("rolled past the %dth attempt: %d", MaxRolls, len(f.fake.tornWorkers))
	}
}

// The drain is not instant, and the tick reads its rows before it: a pod that started while the drain ran is not
// torn down, and the drain does not outlive the tick.
func TestRollStanding_ANewPodUpBeforeTheReReadIsNotTornDown(t *testing.T) {
	ctx := context.Background()
	f := newRollFixture(t)
	f.loop.afterIdle = func() {
		if _, err := f.pool.Exec(context.Background(), `UPDATE sessions SET pod_phase = 'POD_PHASE_PROVISIONING' WHERE id = $1`, f.id); err != nil {
			t.Error(err)
		}
	}
	f.loop.keepStanding(ctx)
	if len(f.fake.tornWorkers) != 0 {
		t.Fatalf("tore down a pod that was already being replaced: %v", f.fake.tornWorkers)
	}
	if f.draining(t) {
		t.Fatal("an abandoned drain must not hold intake")
	}
	// The same, with the new pod built by the new release.
	g := newRollFixture(t)
	g.loop.afterIdle = func() {
		if _, err := g.pool.Exec(context.Background(), `UPDATE sessions SET fleet_version = 'v2' WHERE id = $1`, g.id); err != nil {
			t.Error(err)
		}
	}
	g.loop.keepStanding(ctx)
	if len(g.fake.tornWorkers) != 0 {
		t.Fatalf("tore down a pod that already runs the new release: %v", g.fake.tornWorkers)
	}
	if g.draining(t) {
		t.Fatal("an abandoned drain must not hold intake")
	}
}

// One at a time: a second stale idle character waits for a later tick, and a started character whose pod is not up
// holds the whole tick, so one bad release takes down one character rather than all of them.
func TestRollStanding_OneAtATime(t *testing.T) {
	ctx := context.Background()
	f := newRollFixture(t)
	f.second(t)
	f.loop.keepStanding(ctx)
	if len(f.fake.tornWorkers) != 1 {
		t.Fatalf("torn %v; want one character per tick", f.fake.tornWorkers)
	}
	g := newRollFixture(t)
	other := g.second(t)
	if _, err := g.pool.Exec(ctx, `UPDATE sessions SET pod_phase = 'POD_PHASE_PROVISIONING' WHERE id = $1`, other); err != nil {
		t.Fatal(err)
	}
	g.loop.keepStanding(ctx)
	if len(g.fake.tornWorkers) != 0 {
		t.Fatalf("rolled while another character's pod was coming up: %v", g.fake.tornWorkers)
	}
	// A swept character never gets a pod again: it must not hold every roll back for good.
	if _, err := g.pool.Exec(ctx, `UPDATE sessions SET pod_phase = 'POD_PHASE_TERMINATED', swept_at = now() WHERE id = $1`, other); err != nil {
		t.Fatal(err)
	}
	g.loop.keepStanding(ctx)
	if !slices.Equal(g.fake.tornWorkers, []string{g.id}) {
		t.Fatalf("torn %v; a swept character held the roll back", g.fake.tornWorkers)
	}
}

// A tick cancelled while it tears down (shutdown) still ends the drain: it must not hold intake into the next core.
func TestRollStanding_ACancelledTickStillEndsTheDrain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	f := newRollFixture(t)
	f.fake.onTearDown = func(string) {
		f.assertDraining(t)
		cancel()
	}
	f.loop.keepStanding(ctx)
	if !slices.Equal(f.fake.tornWorkers, []string{f.id}) {
		t.Fatalf("torn %v; want the teardown", f.fake.tornWorkers)
	}
	if f.draining(t) {
		t.Fatal("a cancelled tick left the drain set")
	}
}

// A message that lands between the two idle checks is not rolled over, and its drain does not outlive the tick.
func TestRollStanding_AMessageBetweenTheIdleChecks(t *testing.T) {
	ctx := context.Background()
	f := newRollFixture(t)
	f.loop.afterIdle = func() { put(t, f.pool, f.id, 1, "main2", "human", "discussion", "late") }
	f.loop.keepStanding(ctx)
	if len(f.fake.tornWorkers) != 0 {
		t.Fatalf("rolled over a late message: %v", f.fake.tornWorkers)
	}
	if f.draining(t) {
		t.Fatal("an abandoned drain must not hold intake")
	}
}

// Every guard on its own: with its condition taken out, that case rolls.
func TestRollStanding_NotRolled(t *testing.T) {
	ctx := context.Background()
	rolled := func(f *pinFixture) bool { return len(f.fake.tornWorkers) != 0 }

	t.Run("the same release", func(t *testing.T) {
		f := newRollFixture(t)
		f.release(t, "v2")
		f.loop.keepStanding(ctx)
		if rolled(f) {
			t.Fatal("a current pod was rolled")
		}
	})
	t.Run("an unknown release", func(t *testing.T) {
		f := newRollFixture(t)
		f.release(t, "")
		f.loop.keepStanding(ctx)
		if rolled(f) {
			t.Fatal("a pod with no recorded release was rolled")
		}
	})
	t.Run("a running turn", func(t *testing.T) {
		f := newRollFixture(t)
		put(t, f.pool, f.id, 1, "main2", "human", "discussion", "go")
		put(t, f.pool, f.id, 2, "main2", "agent", "assistant", "working")
		f.loop.keepStanding(ctx)
		if rolled(f) {
			t.Fatal("rolled during a turn")
		}
		if f.draining(t) {
			t.Fatal("a roll must not hold intake")
		}
	})
	t.Run("a waiting message", func(t *testing.T) {
		f := newRollFixture(t)
		put(t, f.pool, f.id, 1, "main2", "human", "discussion", "hello")
		f.loop.keepStanding(ctx)
		if rolled(f) {
			t.Fatal("rolled with a message waiting")
		}
	})
	t.Run("an open decision", func(t *testing.T) {
		f := newRollFixture(t)
		if _, err := f.pool.Exec(ctx, `INSERT INTO decisions (session_id, request_seq, kind, state) VALUES ($1, 1, 'question', 'open')`, f.id); err != nil {
			t.Fatal(err)
		}
		f.loop.keepStanding(ctx)
		if rolled(f) {
			t.Fatal("rolled with an open decision")
		}
	})
	t.Run("a message a moment ago", func(t *testing.T) {
		f := newRollFixture(t)
		if _, err := f.pool.Exec(ctx, `UPDATE sessions SET last_active_at = now() WHERE id = $1`, f.id); err != nil {
			t.Fatal(err)
		}
		f.loop.keepStanding(ctx)
		if rolled(f) {
			t.Fatal("rolled a character mid-conversation")
		}
	})
	t.Run("a stopped character", func(t *testing.T) {
		f := newRollFixture(t)
		if _, err := f.pool.Exec(ctx, `UPDATE sessions SET stopped_at = now() WHERE id = $1`, f.id); err != nil {
			t.Fatal(err)
		}
		f.loop.keepStanding(ctx)
		if rolled(f) {
			t.Fatal("rolled a stopped character")
		}
	})
	t.Run("a pod still provisioning", func(t *testing.T) {
		f := newRollFixture(t)
		if _, err := f.pool.Exec(ctx, `UPDATE sessions SET pod_phase = 'POD_PHASE_PROVISIONING' WHERE id = $1`, f.id); err != nil {
			t.Fatal(err)
		}
		f.loop.keepStanding(ctx)
		if rolled(f) {
			t.Fatal("rolled a row whose pod is still coming up")
		}
	})
	t.Run("three crashes in the last hour", func(t *testing.T) {
		f := newRollFixture(t)
		for i, age := range []string{"1 minute", "2 minutes", "3 minutes"} {
			crash(t, f.pool, f.id, int64(10+i), age)
		}
		f.loop.keepStanding(ctx)
		if rolled(f) {
			t.Fatal("rolled a character whose re-warm has stopped")
		}
	})
	t.Run("auto-roll not wired", func(t *testing.T) {
		f := newPinFixture(t)
		f.live(t)
		f.release(t, "v1")
		f.loop.keepStanding(ctx)
		if rolled(f) {
			t.Fatal("rolled with auto-roll off")
		}
	})
}

// A teardown that fails ends the drain, is not counted as a roll, and is retried on the next tick.
func TestRollStanding_FailingTeardownEndsTheDrainAndRetries(t *testing.T) {
	ctx := context.Background()
	f := newRollFixture(t)
	f.fake.tearErr = context.DeadlineExceeded
	f.loop.keepStanding(ctx)
	if len(f.fake.tornWorkers) != 0 || f.draining(t) {
		t.Fatalf("torn %v draining %v; want no teardown and no drain held", f.fake.tornWorkers, f.draining(t))
	}
	if len(f.loop.rolled) != 0 {
		t.Fatalf("a failed teardown counted as a roll: %v", f.loop.rolled)
	}
	f.fake.tearErr = nil
	f.loop.keepStanding(ctx)
	if !slices.Equal(f.fake.tornWorkers, []string{f.id}) {
		t.Fatalf("the next tick did not try again: %v", f.fake.tornWorkers)
	}
}

// A drain a roll did not finish never outlives the tick: ended for a current pod, and with auto-roll unwired.
func TestRollStanding_ALeftoverDrainIsEnded(t *testing.T) {
	ctx := context.Background()
	f := newRollFixture(t)
	f.release(t, "v2")
	if _, err := f.pool.Exec(ctx, `UPDATE sessions SET drain_started_at = now() WHERE id = $1`, f.id); err != nil {
		t.Fatal(err)
	}
	f.loop.keepStanding(ctx)
	if f.draining(t) || len(f.fake.tornWorkers) != 0 {
		t.Fatalf("draining %v torn %v", f.draining(t), f.fake.tornWorkers)
	}
	g := newPinFixture(t)
	g.live(t)
	g.release(t, "v1")
	if _, err := g.pool.Exec(ctx, `UPDATE sessions SET drain_started_at = now() WHERE id = $1`, g.id); err != nil {
		t.Fatal(err)
	}
	g.loop.keepStanding(ctx)
	if g.draining(t) || len(g.fake.tornWorkers) != 0 {
		t.Fatalf("with auto-roll off: draining %v torn %v", g.draining(t), g.fake.tornWorkers)
	}
}

// A warm that starts the new pod under the teardown keeps its phase and its lease: the write is guarded on the
// phase the row was read at, and never clears a lease.
func TestRollStanding_ANewPodStartingKeepsItsPhaseAndLease(t *testing.T) {
	ctx := context.Background()
	f := newRollFixture(t)
	f.fake.onTearDown = func(string) {
		f.assertDraining(t)
		if _, err := f.pool.Exec(context.Background(), `UPDATE sessions SET pod_phase = 'POD_PHASE_PROVISIONING', lease_id = gen_random_uuid() WHERE id = $1`, f.id); err != nil {
			t.Error(err)
		}
	}
	f.loop.keepStanding(ctx)
	if got := f.phase(t); got != "POD_PHASE_PROVISIONING" {
		t.Fatalf("phase = %s; the new pod's phase was overwritten", got)
	}
	var lease *string
	if err := f.pool.QueryRow(ctx, `SELECT lease_id::text FROM sessions WHERE id = $1`, f.id).Scan(&lease); err != nil {
		t.Fatal(err)
	}
	if lease == nil {
		t.Fatal("the new pod's lease was cleared")
	}
}

// newRoleSession is a one-shot role session (docs/adr/0091 §1) on a repo.
func newRoleSession(t *testing.T, s *Store) string {
	t.Helper()
	id, err := s.Create(context.Background(), CreateParams{TrustSet: "BC", Repo: "dream-analyst", PermissionMode: "default",
		Role: "dev", AgentSpec: []byte("{}"), AgentSpecSHA: "sha-a"})
	if err != nil {
		t.Fatal(err)
	}
	return id
}
