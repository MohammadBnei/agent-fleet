//go:build integration

package sessions

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
	"github.com/MohammadBnei/agent-fleet/core/internal/decisions"
	"github.com/MohammadBnei/agent-fleet/core/internal/metrics"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
)

// The sessions store is what the whole of docs/adr/0048 rests on, and every
// property below is one no compiler can check: the SQL lives in strings, and
// three separate bugs in this rewrite (`s.thread_id does not exist`,
// `column "task_id" does not exist`, and a missing GetSession handler) were
// all invisible until something ran them against a real database.
//
// Runs against real Postgres via dbtest, which applies db/migrations/ — the
// same single source the PreSync hook uses (docs/adr/0030).

func newSession(t *testing.T, ctx context.Context, s *Store) string {
	t.Helper()
	id, err := s.Create(ctx, CreateParams{TrustSet: "BC", Repo: "agent-fleet", Title: "t", Description: "d"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return id
}

// A session's launch mode is chosen at creation (dashboard picker) and read
// back by worker/src/session.ts as launchMode. Two things can silently break
// that and neither is visible without a real database: the INSERT can drop
// the column, and the NOT NULL DEFAULT 'auto' constraint means passing a
// bare NULL is a constraint violation rather than a fallback, which is why
// Create wraps it in COALESCE.
//
// This is the shape of failure agent-fleet/docs/verification-traps.md calls
// "a config value can exist at every layer and reach nothing" — a column, a
// store round-trip, a proto field and a UI control that together did nothing,
// for three minor versions. Assert the value in the row, not the call.
func TestCreate_PersistsTheChosenPermissionMode(t *testing.T) {
	ctx := context.Background()
	s := NewStore(dbtest.NewPool(t))

	for _, mode := range []string{"auto", "plan", "acceptEdits", "dontAsk", "default"} {
		id, err := s.Create(ctx, CreateParams{TrustSet: "BC", Repo: "agent-fleet", Description: "d", PermissionMode: mode})
		if err != nil {
			t.Fatalf("create %q: %v", mode, err)
		}
		got, err := s.Get(ctx, id)
		if err != nil {
			t.Fatalf("get %q: %v", mode, err)
		}
		if got.PermissionMode == nil || *got.PermissionMode != mode {
			t.Errorf("PermissionMode = %v, want %q", got.PermissionMode, mode)
		}
	}

	// Empty means "whatever the column defaults to" — 'auto' since
	// docs/adr/0061. OpenFromProposal still passes nothing.
	id, err := s.Create(ctx, CreateParams{TrustSet: "BC", Repo: "agent-fleet", Description: "d"})
	if err != nil {
		t.Fatalf("create with no mode: %v", err)
	}
	got, err := s.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.PermissionMode == nil || *got.PermissionMode != "auto" {
		t.Errorf("unset PermissionMode stored %v, want the column default \"auto\"", got.PermissionMode)
	}
}

// docs/adr/0077: effort round-trips through its column (000017), and empty
// stores NULL so the worker passes none.
func TestCreate_PersistsTheChosenEffort(t *testing.T) {
	ctx := context.Background()
	s := NewStore(dbtest.NewPool(t))
	for _, effort := range []string{"xhigh", ""} {
		id, err := s.Create(ctx, CreateParams{TrustSet: "BC", Repo: "agent-fleet", Effort: effort})
		if err != nil {
			t.Fatalf("create %q: %v", effort, err)
		}
		got, err := s.Get(ctx, id)
		if err != nil {
			t.Fatalf("get %q: %v", effort, err)
		}
		if (effort == "" && got.Effort != nil) || (effort != "" && (got.Effort == nil || *got.Effort != effort)) {
			t.Errorf("Effort = %v, want %q (empty = NULL)", got.Effort, effort)
		}
	}
}

// Create makes a row and NOTHING else. This is the human gate, expressed
// structurally: no pod exists until a message arrives, and nothing
// machine-initiated produces a message.
func TestCreate_MakesARowWithNoPodAndNoLease(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dbtest.NewPool(t))

	id := newSession(t, ctx, store)
	s, err := store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	if s.PodPhase != nil {
		t.Errorf("a new session must have no pod phase, got %q", *s.PodPhase)
	}
	if s.LeaseID != "" {
		t.Errorf("a new session must hold no lease, got %q", s.LeaseID)
	}
	if s.PermissionMode == nil || *s.PermissionMode != "auto" {
		t.Errorf("sessions start in auto mode (docs/adr/0061), got %v", s.PermissionMode)
	}
	live, err := store.CountLivePods(ctx)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if live != 0 {
		t.Errorf("CreateSession consumed a concurrency slot (live=%d) — it must not", live)
	}
}

// A pod that spoke is running: the 60s reconcile alone moved the row off
// SCHEDULED, so a working pod read "scheduled" for up to a minute. A human's
// message proves nothing about the pod.
func TestTouchActive_APodThatSpokeIsRunning(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dbtest.NewPool(t))
	id := newSession(t, ctx, store)
	if err := store.SetPodPhase(ctx, id, "POD_PHASE_SCHEDULED", ""); err != nil {
		t.Fatal(err)
	}
	phase := func() string {
		t.Helper()
		sess, err := store.Get(ctx, id)
		if err != nil || sess.PodPhase == nil {
			t.Fatalf("get: %v", err)
		}
		return *sess.PodPhase
	}
	if err := store.TouchActive(ctx, id, "human", "discussion"); err != nil {
		t.Fatal(err)
	}
	if got := phase(); got != "POD_PHASE_SCHEDULED" {
		t.Errorf("after a human message: %s, want SCHEDULED", got)
	}
	if err := store.TouchActive(ctx, id, "agent", "assistant"); err != nil {
		t.Fatal(err)
	}
	if got := phase(); got != "POD_PHASE_RUNNING" {
		t.Errorf("after the agent spoke: %s, want RUNNING", got)
	}
	// Core's own entries are not the pod speaking.
	for _, from := range []string{"fleet", "system"} {
		if err := store.SetPodPhase(ctx, id, "POD_PHASE_SCHEDULED", ""); err != nil {
			t.Fatal(err)
		}
		if err := store.TouchActive(ctx, id, from, "system"); err != nil {
			t.Fatal(err)
		}
		if got := phase(); got != "POD_PHASE_SCHEDULED" {
			t.Errorf("after a %s entry: %s, want SCHEDULED", from, got)
		}
	}
	if err := store.SetPodPhase(ctx, id, "POD_PHASE_PROVISIONING", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.TouchActive(ctx, id, "fleet", "system"); err != nil {
		t.Fatal(err)
	}
	if got := phase(); got != "POD_PHASE_PROVISIONING" {
		t.Errorf("after a fleet entry: %s, want PROVISIONING", got)
	}
	if err := store.SetPodPhase(ctx, id, "POD_PHASE_TERMINATED", "stopped"); err != nil {
		t.Fatal(err)
	}
	if err := store.TouchActive(ctx, id, "agent", "result"); err != nil {
		t.Fatal(err)
	}
	if got := phase(); got != "POD_PHASE_TERMINATED" {
		t.Errorf("a torn-down pod came back as %s", got)
	}
}

// ReserveSlot resets the per-pod state, and getting this wrong is how
// docs/adr/0040's dead-pod hole reopens: a sweep would act on the PREVIOUS
// pod's history and tear down the replacement seconds after it started.
func TestReserveSlot_ResetsPerPodStateForTheNewPod(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)
	id := newSession(t, ctx, store)

	// Simulate a previous pod that was told to stop and had been heard from.
	if _, err := store.ReserveSlot(ctx, id, Caps{MaxLive: 5}); err != nil {
		t.Fatalf("first reserve: %v", err)
	}
	if err := store.TouchActive(ctx, id, "agent", "assistant"); err != nil {
		t.Fatalf("touch: %v", err)
	}
	if err := store.MarkStopRequested(ctx, id); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if err := store.SetPodPhase(ctx, id, "POD_PHASE_TERMINATED", "stopped"); err != nil {
		t.Fatalf("phase: %v", err)
	}
	// A human moved this session out of default mode. That choice belongs to
	// the session, not the pod, and must outlive the teardown — a session
	// silently reverting to `default` on warm re-prompts for everything the
	// human already decided not to be asked about.
	if err := store.SetPermissionMode(ctx, id, "acceptEdits"); err != nil {
		t.Fatalf("set mode: %v", err)
	}

	before, err := store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	// Warm: a second pod for the same session.
	lease2, err := store.ReserveSlot(ctx, id, Caps{MaxLive: 5})
	if err != nil {
		t.Fatalf("warm reserve: %v", err)
	}
	after, err := store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	// stop_requested_at is a column, not a struct field — nothing reads it
	// back except the sweep query, so this asserts against the column.
	var stopStillSet bool
	if err := pool.QueryRow(ctx,
		`SELECT stop_requested_at IS NOT NULL FROM sessions WHERE id = $1`, id).Scan(&stopStillSet); err != nil {
		t.Fatalf("read stop_requested_at: %v", err)
	}
	if stopStillSet {
		t.Error("a warmed session inherited the previous pod's stop request — the grace sweep " +
			"would tear the new pod down almost immediately")
	}
	if after.ActivitySeen {
		t.Error("activity_seen survived into the new pod: the startup-stall sweep is now blind " +
			"to a replacement pod that comes up and says nothing (docs/adr/0040)")
	}
	if before.LeaseID != "" && before.LeaseID == after.LeaseID {
		t.Error("warm reused the old lease — a lingering pod could still overwrite agent_session_id")
	}
	if lease2 == "" {
		t.Error("ReserveSlot returned an empty lease")
	}
	if after.PermissionMode == nil || *after.PermissionMode != "acceptEdits" {
		t.Errorf("permission mode did not survive the warm: got %v, want acceptEdits — "+
			"the human's choice is a property of the session, not of the pod that died", after.PermissionMode)
	}
}

// A decision the previous pod was waiting on cannot survive into the next one.
//
// Nothing else closes these out: the worker denies its pending permissions on
// Stop with interrupt:true, which records no resolution, and a crashed or
// idle-swept pod never gets that far. Since pending_decisions is a live count
// over the transcript, an unresolved request keeps the session rendering as
// blocked forever — with allow/deny buttons that reach no pod, and no way for
// the replacement pod to help, because it streams from a cursor above them and
// never sees them at all.
//
// Only permission_request is closed. A question is DELIBERATELY spared: its
// answer is a durable transcript row keyed by the question's own seq, delivered
// to the next pod on warm (StreamHumanMessages replays it above RESUME_FROM_SEQ
// and worker/src/session.ts feeds it in as a turn). So a blocking question can
// outlive its pod and be answered days later on the same card — stale-closing
// it would auto-answer it the instant the pod warms, destroying the exact
// answer the human was about to give.
func TestReserveSlot_ResolvesDecisionsTheDeadPodLeftBehind(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)
	id := newSession(t, ctx, store)

	appendEntry := appender(t, pool, id)

	answered := 3
	appendEntry(1, "permission_request", `{"tool":"Bash"}`, nil)
	appendEntry(2, "question", `[{"question":"which?"}]`, nil)
	appendEntry(answered, "permission_request", `{"tool":"Edit"}`, nil)
	appendEntry(4, "permission_response", `{"behavior":"allow"}`, &answered)

	before, err := store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if before.PendingDecisions != 2 {
		t.Fatalf("fixture is wrong: want 2 unanswered decisions, got %d", before.PendingDecisions)
	}

	if _, err := store.ReserveSlot(ctx, id, Caps{MaxLive: 5}); err != nil {
		t.Fatalf("reserve: %v", err)
	}

	after, err := store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	// Exactly one decision remains: the seq-2 question. The two stranded
	// permissions were closed; the question was spared so its human answer can
	// still land on the next warm.
	if after.PendingDecisions != 1 {
		t.Errorf("%d decision(s) pending after warm, want 1 (the question survives, both "+
			"permissions are closed)", after.PendingDecisions)
	}

	// The already-answered request must not collect a second reply: the count
	// would be right either way, but the transcript a human reads would show a
	// decision being made twice, the second time by nobody.
	var replies int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM transcript WHERE session_id = $1 AND reply_to_seq = $2`, id, answered).Scan(&replies); err != nil {
		t.Fatalf("count replies: %v", err)
	}
	if replies != 1 {
		t.Errorf("the answered request collected %d replies, want 1", replies)
	}

	// The question must NOT have been auto-answered — no reply may point at its
	// seq. If it were, the human's real answer arriving later would be a second,
	// conflicting reply to a question the dashboard already treats as resolved.
	var questionReplies int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM transcript WHERE session_id = $1 AND reply_to_seq = 2`, id).Scan(&questionReplies); err != nil {
		t.Fatalf("count question replies: %v", err)
	}
	if questionReplies != 0 {
		t.Errorf("the question was auto-answered on warm (%d replies) — its human answer must "+
			"still be deliverable on the next pod", questionReplies)
	}
}

// The cap is only a real ceiling if the transaction that checks it also writes
// the state it counts.
//
// The count reads pod_phase, and the phase is otherwise set asynchronously —
// after CreateWorkerPod reaches the provisioner and its event round-trips back.
// Without this write the advisory lock would serialize callers around a number
// none of them moved, so every warm arriving inside that window would read the
// same stale count and all of them would pass.
func TestReserveSlot_CountsAgainstTheCapImmediately(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)
	id := newSession(t, ctx, store)

	if _, err := store.ReserveSlot(ctx, id, Caps{MaxLive: 5}); err != nil {
		t.Fatalf("reserve: %v", err)
	}

	live, err := store.CountLivePods(ctx)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if live != 1 {
		t.Errorf("live pods = %d immediately after ReserveSlot, want 1 — until the provisioner's "+
			"event arrives the slot is invisible, and concurrent warms would all be admitted", live)
	}
}

// The lease exists for exactly one reason. A torn-down pod finishing its
// shutdown must not be able to overwrite the resume identity of the pod that
// replaced it — otherwise the next warm resumes the wrong SDK session, or
// none.
func TestSaveAgentSessionID_StaleLeaseCannotClobberTheNewPod(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dbtest.NewPool(t))
	id := newSession(t, ctx, store)

	oldLease, err := store.ReserveSlot(ctx, id, Caps{MaxLive: 5})
	if err != nil {
		t.Fatalf("reserve 1: %v", err)
	}
	ok, err := store.SaveAgentSessionID(ctx, id, "sdk-pod-1", "claude-opus-4-8", oldLease)
	if err != nil || !ok {
		t.Fatalf("first save: ok=%v err=%v", ok, err)
	}

	newLease, err := store.ReserveSlot(ctx, id, Caps{MaxLive: 5})
	if err != nil {
		t.Fatalf("reserve 2: %v", err)
	}
	if _, err := store.SaveAgentSessionID(ctx, id, "sdk-pod-2", "", newLease); err != nil {
		t.Fatalf("second save: %v", err)
	}

	// The dying pod-1 writes late.
	ok, err = store.SaveAgentSessionID(ctx, id, "sdk-pod-1-late", "", oldLease)
	if err != nil {
		t.Fatalf("late save errored: %v", err)
	}
	if ok {
		t.Error("a stale lease was allowed to write — this is not an error, it must be a no-op")
	}

	s, err := store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if s.AgentSessionID == nil || *s.AgentSessionID != "sdk-pod-2" {
		t.Fatalf("resume identity clobbered by the dead pod: got %v, want sdk-pod-2", s.AgentSessionID)
	}
}

// Archived sessions must not hold slots or be reservable. An archived session
// that still counted would be a permanent, invisible drain on the cap — the
// wedge again, just arrived at from a different direction.
func TestArchive_ReleasesTheSlotAndBlocksFurtherReservation(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dbtest.NewPool(t))
	id := newSession(t, ctx, store)

	if _, err := store.ReserveSlot(ctx, id, Caps{MaxLive: 5}); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if err := store.SetPodPhase(ctx, id, "POD_PHASE_RUNNING", ""); err != nil {
		t.Fatalf("phase: %v", err)
	}
	if err := store.Archive(ctx, id); err != nil {
		t.Fatalf("archive: %v", err)
	}

	live, err := store.CountLivePods(ctx)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if live != 0 {
		t.Errorf("an archived session still counts toward the cap (live=%d)", live)
	}
	if _, err := store.ReserveSlot(ctx, id, Caps{MaxLive: 5}); err == nil {
		t.Error("an archived session was reservable — Warm must be impossible after archive")
	}
}

// Delete is a real DELETE now, and it only works because transcript CASCADEs.
// This is the FK pair that let deleted_at/SoftDelete die; if either side is
// dropped in a future migration, this fails with a foreign-key violation
// rather than silently reintroducing the soft-delete blocker.
func TestDelete_CascadesTranscriptAndDetachesProposals(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)
	id := newSession(t, ctx, store)

	if _, err := pool.Exec(ctx, `
		INSERT INTO transcript (session_id, seq, "from", text, type, idempotency_key)
		VALUES ($1, 0, 'human', 'hello', 'discussion', 'k1')`, id); err != nil {
		t.Fatalf("insert transcript: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO proposals (repo, source, dedup_key, title, body, session_id)
		VALUES ('agent-fleet', 'alert', 'dk1', 'ttl', 'body', $1)`, id); err != nil {
		t.Fatalf("insert proposal: %v", err)
	}

	if err := store.Delete(ctx, id); err != nil {
		t.Fatalf("delete: %v", err)
	}

	var entries int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM transcript WHERE session_id = $1`, id).Scan(&entries); err != nil {
		t.Fatalf("count transcript: %v", err)
	}
	if entries != 0 {
		t.Errorf("transcript did not cascade: %d rows survive their session", entries)
	}

	var orphaned int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM proposals WHERE session_id IS NULL`).Scan(&orphaned); err != nil {
		t.Fatalf("count proposals: %v", err)
	}
	if orphaned != 1 {
		t.Errorf("proposal should survive with session_id NULL, got %d such rows", orphaned)
	}
}

// A card the bridge saw open and that left open before its terminal event went out (Archive withdraws it) is
// lost when the session is deleted; so is one already closed whose event is pending. A card the bridge
// never saw, or already saw close, is not.
func TestDelete_CountsCardsTheBridgeStillHasOpen(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)
	id := newSession(t, ctx, store)
	for i, c := range []struct{ state, bridge string }{
		{"withdrawn", "open"}, {"answered", "open"}, {"open", "open"}, // lost
		{"open", ""}, {"withdrawn", "withdrawn"}, // not lost
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO decisions (kind, session_id, request_seq, state, subject, bridge_state)
			VALUES ('card', $1, $2, $3, $4, NULLIF($5, ''))`, id, i+1, c.state, fmt.Sprintf("s/%d", i), c.bridge); err != nil {
			t.Fatalf("insert card: %v", err)
		}
	}
	before := testutil.ToFloat64(metrics.CardEventsLost)
	if err := store.Delete(ctx, id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got := testutil.ToFloat64(metrics.CardEventsLost) - before; got != 3 {
		t.Errorf("lost = %v, want 3", got)
	}
	if err := store.Delete(ctx, id); err != ErrNotFound {
		t.Errorf("second delete = %v, want ErrNotFound", err)
	}
}

// Migration 000042's trigger: no writer, parameterised or not, reopens a closed decision.
func TestDecisionsCannotReopen(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)
	id := newSession(t, ctx, store)
	if _, err := pool.Exec(ctx, `INSERT INTO decisions (kind, session_id, request_seq, state, subject) VALUES ('card', $1, 1, 'withdrawn', 's/1')`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE decisions SET state = $2 WHERE session_id = $1`, id, "open"); err == nil {
		t.Error("a withdrawn decision was reopened")
	}
}

// The three sweeps all filter on live phases, and each one tearing down the
// wrong session is a live pod killed under a human mid-conversation. They are
// exercised together because their overlap is the risky part: a session must
// appear in exactly the sweep that describes it.
func TestSweepQueries_SelectOnlyTheSessionsTheyDescribe(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)

	// Live, freshly active, never stopped — must appear in NO sweep.
	healthy := newSession(t, ctx, store)
	if _, err := store.ReserveSlot(ctx, healthy, Caps{MaxLive: 5}); err != nil {
		t.Fatalf("reserve healthy: %v", err)
	}
	if err := store.SetPodPhase(ctx, healthy, "POD_PHASE_RUNNING", ""); err != nil {
		t.Fatalf("phase: %v", err)
	}
	// Human asks, pod answers — both halves, because they now mean different
	// things: the human append moves last_active_at, the agent append is what
	// proves the pod came up (see TouchActive).
	if err := store.TouchActive(ctx, healthy, "human", "discussion"); err != nil {
		t.Fatalf("touch: %v", err)
	}
	if err := store.TouchActive(ctx, healthy, "agent", "assistant"); err != nil {
		t.Fatalf("touch: %v", err)
	}

	// Live, stop requested well past grace.
	stopped := newSession(t, ctx, store)
	if _, err := store.ReserveSlot(ctx, stopped, Caps{MaxLive: 5}); err != nil {
		t.Fatalf("reserve stopped: %v", err)
	}
	if err := store.SetPodPhase(ctx, stopped, "POD_PHASE_RUNNING", ""); err != nil {
		t.Fatalf("phase: %v", err)
	}
	if err := store.MarkStopRequested(ctx, stopped); err != nil {
		t.Fatalf("stop: %v", err)
	}

	// Live, active long ago — the idle case.
	idle := newSession(t, ctx, store)
	if _, err := store.ReserveSlot(ctx, idle, Caps{MaxLive: 5}); err != nil {
		t.Fatalf("reserve idle: %v", err)
	}
	if err := store.SetPodPhase(ctx, idle, "POD_PHASE_RUNNING", ""); err != nil {
		t.Fatalf("phase: %v", err)
	}
	if err := store.TouchActive(ctx, idle, "agent", "assistant"); err != nil {
		t.Fatalf("touch: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE sessions SET last_active_at = now() - interval '2 hours' WHERE id = $1`, idle); err != nil {
		t.Fatalf("backdate: %v", err)
	}

	// A zero grace/timeout makes "overdue" mean "at all", so the healthy
	// session's absence is a statement about the WHERE clause, not about
	// timing luck.
	overdue, err := store.ListOverdueStopIDs(ctx, 0)
	if err != nil {
		t.Fatalf("overdue: %v", err)
	}
	if !contains(overdue, stopped) {
		t.Error("a stop past its grace was not swept — nothing else kills a runaway agent")
	}
	if contains(overdue, healthy) || contains(overdue, idle) {
		t.Errorf("stop sweep caught a session that was never stopped: %v", overdue)
	}

	idles, err := store.ListIdleSessionIDs(ctx, time.Hour)
	if err != nil {
		t.Fatalf("idle: %v", err)
	}
	if !contains(idles, idle) {
		t.Error("a session idle for 2h was not caught by a 1h idle timeout")
	}
	if contains(idles, healthy) {
		t.Error("the idle sweep caught a session active seconds ago — this kills live conversations")
	}

	// Startup stall is gated on activity_seen, which only a NON-human append
	// sets — see TestListStartupStalledIDs_AHumanMessageIsNotProofOfAPod.
	stalled, err := store.ListStartupStalledIDs(ctx, 0)
	if err != nil {
		t.Fatalf("stalled: %v", err)
	}
	if contains(stalled, healthy) || contains(stalled, idle) {
		t.Errorf("startup-stall caught a session that HAS been heard from: %v", stalled)
	}
	if !contains(stalled, stopped) {
		t.Error("a pod that came up and never said anything must be startup-stalled")
	}
}

// TestListStartupStalledIDs_AHumanMessageIsNotProofOfAPod replays the exact
// live sequence that made docs/adr/0040's startup-stall sweep dead code on the
// only path that creates pods.
//
// PostMessage warms and THEN appends — that order is load-bearing (docs/adr/
// 0048: a message appended before the pod exists lands below its cursor and is
// never delivered). ReserveSlot clears activity_seen for the new pod; the
// human's own provisioning message set it right back to true milliseconds
// later, because TouchActive set it on every append regardless of origin.
// `WHERE NOT activity_seen` then matched nothing, ever.
//
// Found on a kind cluster by pointing repos.image at an image that does not
// exist: three sessions whose pods never pulled a layer all sat at
// activity_seen = true, holding their slots until the 30-minute idle sweep
// instead of the 3-minute stall sweep written for exactly this.
func TestListStartupStalledIDs_AHumanMessageIsNotProofOfAPod(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)

	// The real ordering: reserve (clears activity_seen), then the human's
	// message lands. No pod ever speaks — it is ImagePullBackOff.
	stalled := newSession(t, ctx, store)
	if _, err := store.ReserveSlot(ctx, stalled, Caps{MaxLive: 5}); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if err := store.SetPodPhase(ctx, stalled, "POD_PHASE_SCHEDULED", ""); err != nil {
		t.Fatalf("phase: %v", err)
	}
	if err := store.TouchActive(ctx, stalled, "human", "discussion"); err != nil {
		t.Fatalf("touch: %v", err)
	}

	ids, err := store.ListStartupStalledIDs(ctx, 0)
	if err != nil {
		t.Fatalf("stalled: %v", err)
	}
	if !contains(ids, stalled) {
		t.Error("a pod that never spoke was not startup-stalled — the human's own " +
			"provisioning message marked it as having reported activity, so the " +
			"sweep can never fire and the session holds a slot until the idle timeout")
	}

	// The other direction: once the pod speaks, a later human message must not
	// un-see it. activity_seen is OR'd, never assigned.
	spoke := newSession(t, ctx, store)
	if _, err := store.ReserveSlot(ctx, spoke, Caps{MaxLive: 5}); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if err := store.SetPodPhase(ctx, spoke, "POD_PHASE_RUNNING", ""); err != nil {
		t.Fatalf("phase: %v", err)
	}
	if err := store.TouchActive(ctx, spoke, "agent", "assistant"); err != nil {
		t.Fatalf("touch: %v", err)
	}
	if err := store.TouchActive(ctx, spoke, "human", "discussion"); err != nil {
		t.Fatalf("touch: %v", err)
	}

	ids, err = store.ListStartupStalledIDs(ctx, 0)
	if err != nil {
		t.Fatalf("stalled: %v", err)
	}
	if contains(ids, spoke) {
		t.Error("a human message after the pod spoke un-set activity_seen — this " +
			"tears down a live session mid-conversation")
	}
}

// Retention GC must never reclaim the disk of a session with a live pod —
// that is deleting the working tree out from under a running agent, which is
// the uncommitted-work loss docs/DECISIONS.md records happening twice.
func TestListRetentionExpired_NeverIncludesALivePod(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)

	live := newSession(t, ctx, store)
	if err := store.SetPodPhase(ctx, live, "POD_PHASE_RUNNING", ""); err != nil {
		t.Fatalf("phase: %v", err)
	}
	dead := newSession(t, ctx, store)
	if err := store.SetPodPhase(ctx, dead, "POD_PHASE_TERMINATED", ""); err != nil {
		t.Fatalf("phase: %v", err)
	}

	// A character stopped for longer than the window is not swept: swept, it could never be spoken to again.
	standing, err := store.Create(ctx, CreateParams{TrustSet: "AB", Repo: "notes", DefinitionName: "a", DefinitionSHA: "sha1", Owner: "client:standing:a",
		Invoker: "standing:a", Visibility: "private", Lifecycle: Standing, ThreadKey: "main", StartedBy: "root"})
	if err != nil {
		t.Fatalf("standing: %v", err)
	}
	if err := store.SetPodPhase(ctx, standing, "POD_PHASE_TERMINATED", ""); err != nil {
		t.Fatalf("phase: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE sessions SET created_at = now() - interval '30 days', last_active_at = NULL`); err != nil {
		t.Fatalf("backdate: %v", err)
	}

	expired, err := store.ListRetentionExpired(ctx, 14*24*time.Hour)
	if err != nil {
		t.Fatalf("expired: %v", err)
	}
	if contains(expired, standing) {
		t.Fatal("GC selected a standing character: its next message would be refused for good")
	}
	// The same character, once archived (deleted), loses its disk like any other: it can never be woken.
	if _, err := pool.Exec(ctx, `UPDATE sessions SET archived_at = now() WHERE id = $1`, standing); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if expired, err = store.ListRetentionExpired(ctx, 14*24*time.Hour); err != nil || !contains(expired, standing) {
		t.Fatalf("an archived character's disk stays for ever: %v %v", expired, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET archived_at = NULL WHERE id = $1`, standing); err != nil {
		t.Fatalf("unarchive: %v", err)
	}
	if contains(expired, live) {
		t.Fatal("GC selected a session with a RUNNING pod — this deletes a working tree mid-session")
	}
	if !contains(expired, dead) {
		t.Error("a 30-day-old terminated session was not GC-eligible under a 14-day retention")
	}

	// Once swept, it must not come back round — otherwise every GC pass
	// re-deletes the same directories forever.
	if err := store.MarkSwept(ctx, dead); err != nil {
		t.Fatalf("mark swept: %v", err)
	}
	expired, err = store.ListRetentionExpired(ctx, 14*24*time.Hour)
	if err != nil {
		t.Fatalf("expired 2: %v", err)
	}
	if contains(expired, dead) {
		t.Error("an already-swept session is still GC-eligible")
	}
}

// description is nullable in the schema and Session.Description is a plain
// string, so a single NULL row failed the scan — and List() returns one error
// for the whole query, so that one row emptied the console, the reconcile
// loop's view of the fleet, and the live-state gauge at once. Create() writes
// ” rather than NULL, which is exactly why this went unnoticed: docs/adr/0048
// made description a vestigial label nothing sets on purpose any more, so
// "every writer passes a non-NULL" is a convention, not a constraint.
//
// Found by seeding a row with the column omitted, which is what any hand-run
// INSERT does.
func TestList_SurvivesANullDescription(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)

	var id string
	if err := pool.QueryRow(ctx,
		`INSERT INTO sessions (repo, title) VALUES ('agent-fleet', 'no description') RETURNING id`,
	).Scan(&id); err != nil {
		t.Fatalf("insert: %v", err)
	}

	if _, err := store.Get(ctx, id); err != nil {
		t.Fatalf("Get with a NULL description: %v", err)
	}
	rows, err := store.List(ctx, 100, "")
	if err != nil {
		t.Fatalf("List with a NULL description in the table: %v", err)
	}
	if !contains(ids(rows), id) {
		t.Error("the NULL-description session is missing from List")
	}
}

// A word that appears only inside a transcript row — never in the session's
// own labels — must still surface that session through List's query param, and
// an empty query must leave the default ordering untouched.
func TestList_QueryMatchesTranscriptText(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)

	hit := newSession(t, ctx, store)
	miss := newSession(t, ctx, store)
	if _, err := pool.Exec(ctx, `
		INSERT INTO transcript (session_id, seq, "from", text, type, idempotency_key)
		VALUES ($1, 0, 'human', 'please investigate the flux capacitor', 'discussion', 'k1')`, hit); err != nil {
		t.Fatalf("insert transcript: %v", err)
	}

	rows, err := store.List(ctx, 100, "capacitor")
	if err != nil {
		t.Fatalf("List with query: %v", err)
	}
	if !contains(ids(rows), hit) {
		t.Error("transcript-only match missing from query results")
	}
	if contains(ids(rows), miss) {
		t.Error("non-matching session leaked into query results")
	}

	// Empty query = unfiltered listing: both sessions present.
	all, err := store.List(ctx, 100, "")
	if err != nil {
		t.Fatalf("List empty query: %v", err)
	}
	if !contains(ids(all), hit) || !contains(ids(all), miss) {
		t.Error("empty query dropped a session")
	}
}

func ids(rows []Session) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.ID
	}
	return out
}

func contains(ids []string, id string) bool {
	for _, v := range ids {
		if v == id {
			return true
		}
	}
	return false
}

// UpdateMeta sets each field independently: a nil pointer must leave that
// column alone, so the set_session_meta tool can set a title without wiping
// the description (the whole point of the COALESCE).
func TestUpdateMeta_LeavesOmittedFieldUnchanged(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dbtest.NewPool(t))
	// No owner title, so the agent may set one.
	id, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "agent-fleet", Description: "d"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	newTitle := "renamed"
	if err := store.UpdateMeta(ctx, id, &newTitle, nil); err != nil {
		t.Fatalf("update title: %v", err)
	}
	s, err := store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if s.Title == nil || *s.Title != "renamed" {
		t.Errorf("title not updated, got %v", s.Title)
	}
	if s.Description != "d" {
		t.Errorf("description clobbered by a title-only update, got %q", s.Description)
	}

	newDesc := "redescribed"
	if err := store.UpdateMeta(ctx, id, nil, &newDesc); err != nil {
		t.Fatalf("update description: %v", err)
	}
	s, err = store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if s.Description != "redescribed" {
		t.Errorf("description not updated, got %q", s.Description)
	}
	if s.Title == nil || *s.Title != "renamed" {
		t.Errorf("title clobbered by a description-only update, got %v", s.Title)
	}
}

// An untitled session (the dialog sends no title when none is typed) takes the
// agent's; a titled one refuses it.
func TestUpdateMeta_UntitledTakesTheAgentsTitle(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dbtest.NewPool(t))
	untitled, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "agent-fleet"})
	if err != nil {
		t.Fatal(err)
	}
	titled, err := store.Create(ctx, CreateParams{TrustSet: "BC", Repo: "agent-fleet", Title: "mine"})
	if err != nil {
		t.Fatal(err)
	}
	agent := "agent's"
	for _, id := range []string{untitled, titled} {
		if err := store.UpdateMeta(ctx, id, &agent, nil); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range map[string]string{untitled: "agent's", titled: "mine"} {
		s, err := store.Get(ctx, id)
		if err != nil || s.Title == nil || *s.Title != want {
			t.Errorf("title = %v (err %v), want %q", s.Title, err, want)
		}
	}
}

// The owner's title from the new-session dialog wins over the agent's own.
func TestUpdateMeta_KeepsTheOwnersTitle(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dbtest.NewPool(t))
	id := newSession(t, ctx, store) // title "t", given at creation
	agentTitle, desc := "the agent's title", "about"
	if err := store.UpdateMeta(ctx, id, &agentTitle, &desc); err != nil {
		t.Fatal(err)
	}
	s, err := store.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if s.Title == nil || *s.Title != "t" {
		t.Errorf("owner title overwritten: %v", s.Title)
	}
	if s.Description != "about" {
		t.Errorf("description not updated: %q", s.Description)
	}
}

// A session's images are recorded at dispatch and then left alone: the point
// of showing them is answering "which build is this session on?", and a
// session warmed before a fleet upgrade is still on the older worker until its
// next warm. Reading today's defaults instead would be right only outside the
// window anyone asks in.
//
// Also guards the scan: both columns are NOT NULL DEFAULT ” and land in plain
// Go strings, so a session that never had a pod must still read back — the
// failure mode a nullable column would have is not one bad row, it is List
// returning a single error and blanking the whole console.
func TestSetPodImages_RoundTrips(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dbtest.NewPool(t))

	id := newSession(t, ctx, store)
	fresh, err := store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if fresh.WorkerImage != "" || fresh.SidecarImage != "" {
		t.Errorf("a session with no pod must report no images, got %q/%q", fresh.WorkerImage, fresh.SidecarImage)
	}

	if err := store.SetPodImages(ctx, id, "reg/worker:3.5.4", "reg/sidecar:3.5.4", "6.22.1"); err != nil {
		t.Fatalf("set pod images: %v", err)
	}
	got, err := store.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.WorkerImage != "reg/worker:3.5.4" || got.SidecarImage != "reg/sidecar:3.5.4" || got.FleetVersion != "6.22.1" {
		t.Errorf("images = %q/%q @ %q, want what was written", got.WorkerImage, got.SidecarImage, got.FleetVersion)
	}

	// List shares selectCols with Get; a column added to one and forgotten in
	// the other is exactly what that shared constant exists to prevent.
	list, err := store.List(ctx, 50, "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, s := range list {
		if s.ID == id && s.WorkerImage != "reg/worker:3.5.4" {
			t.Errorf("List dropped worker_image: got %q", s.WorkerImage)
		}
	}
}

// A permission's pod cannot be replaced; a question's can. The idle sweep has
// to know the difference, and until now it knew neither.
//
// Reported live 2026-08-19: "a message said I had not responded to a question
// in time, and now the pod is dead." Core's own log, on the operator's
// editable-blog session, 30 minutes after it asked:
//
//	sessions loop: idle timeout, tearing down pod  after=1800000000000
//
// The first version of this fix exempted EVERY pending decision, and that was
// wrong: docs/adr/0050 decided a question's pod is free to die precisely
// because the answer is a durable row delivered to the next pod, and with
// MAX_IN_FLIGHT_TASKS=5 one forgotten subsidiary question would have held 20%
// of the fleet forever. A permission is the opposite — its allow/deny is bound
// to one live pod's canUseTool promise, so reaping the pod destroys the turn
// and the human's later click reaches nothing.
func TestListIdleSessionIDs_APermissionHoldsThePodButAQuestionDoesNot(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	store := NewStore(pool)

	live := func(id string) {
		if _, err := store.ReserveSlot(ctx, id, Caps{MaxLive: 5}); err != nil {
			t.Fatalf("reserve: %v", err)
		}
		if err := store.SetPodPhase(ctx, id, "POD_PHASE_RUNNING", ""); err != nil {
			t.Fatalf("phase: %v", err)
		}
		if err := store.TouchActive(ctx, id, "agent", "assistant"); err != nil {
			t.Fatalf("touch: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`UPDATE sessions SET last_active_at = now() - interval '2 hours' WHERE id = $1`, id); err != nil {
			t.Fatalf("backdate: %v", err)
		}
	}
	ask := func(id string, seq int64, kind string) {
		appender(t, pool, id)(int(seq), kind, `{}`, nil)
	}
	answer := func(id string, seq, replyTo int64, kind string) {
		r := int(replyTo)
		appender(t, pool, id)(int(seq), kind, `{}`, &r)
	}

	// Quiet for two hours with nothing outstanding — what the sweep is for.
	quiet := newSession(t, ctx, store)
	live(quiet)

	// Quiet because it asked a question. Its pod is expendable: the answer is a
	// durable row, and AnswerQuestion warms a fresh pod to deliver it.
	asking := newSession(t, ctx, store)
	live(asking)
	ask(asking, 1, "question")

	// Quiet because it is waiting on a permission. This pod must survive.
	permitting := newSession(t, ctx, store)
	live(permitting)
	ask(permitting, 1, "permission_request")

	// Answered two hours ago — nothing outstanding, so the clock applies again.
	answered := newSession(t, ctx, store)
	live(answered)
	ask(answered, 1, "permission_request")
	answer(answered, 2, 1, "permission_response")

	ids, err := store.ListIdleSessionIDs(ctx, time.Hour)
	if err != nil {
		t.Fatalf("idle: %v", err)
	}
	if !contains(ids, quiet) {
		t.Error("a genuinely idle session was not swept — the timeout still has to work")
	}
	if contains(ids, permitting) {
		t.Error("swept a session waiting on an unanswered PERMISSION: the pod that owns the canUseTool promise is gone, so the human's allow/deny now reaches nothing")
	}
	if !contains(ids, asking) {
		t.Error("held a pod for an unanswered QUESTION: adr/0050 frees it deliberately, and five of these would wedge the fleet")
	}
	if !contains(ids, answered) {
		t.Error("a session whose permission was answered two hours ago is idle again and must sweep")
	}
}

// appender writes transcript entries the way core does, through the
// transcript store with the decisions hook (docs/adr/0082 §5), since
// pending_decisions and the idle sweep read the decisions it writes. Each
// entry must land at seq, so the fixture says where its replies point: the
// store numbers from 0, and a gap below seq is filled with discussion.
func appender(t *testing.T, pool *pgxpool.Pool, id string) func(seq int, kind, text string, replyTo *int) {
	tr := transcript.NewPostgresStore(pool, decisions.OnAppend)
	return func(seq int, kind, text string, replyTo *int) {
		t.Helper()
		next, err := tr.LatestSeq(context.Background(), id)
		for ; err == nil && next < int64(seq); next++ {
			_, err = tr.Append(context.Background(), id, "human", "filler", "discussion", "")
		}
		if err != nil {
			t.Fatalf("fill below seq %d: %v", seq, err)
		}
		key := fmt.Sprintf("k-%d", seq)
		var got int64
		if replyTo == nil {
			got, err = tr.Append(context.Background(), id, "agent", text, kind, key)
		} else {
			got, err = tr.AppendReply(context.Background(), id, "human", text, kind, key, int64(*replyTo))
		}
		if err != nil || got != int64(seq) {
			t.Fatalf("append %s: seq %d, %v; the fixture wants seq %d", kind, got, err, seq)
		}
	}
}
