package sessions

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// CrashWindow and MaxCrashes: the third crash entry inside the window stops the re-warm (docs/adr/0084 §3).
	CrashWindow = time.Hour
	MaxCrashes  = 3
	// RewarmBackoff is the first back-off; it doubles per crash entry of the window.
	RewarmBackoff = 10 * time.Second
	// MaxBackoff caps the doubling, so a warm that keeps failing is tried hourly, not never and not every tick.
	MaxBackoff = time.Hour
	// DrainDeadline is a thread's turn deadline (15 minutes, docs/adr/0084 §4) plus a minute for the pod to
	// report it: a drain waits no longer than this for a running turn.
	DrainDeadline = 16 * time.Minute
	// PodLifetime is the provisioner's cap on a pod's life, and so on its vault token (grpcserver podLifetime).
	// A character is replaced through the re-pin drain once its pod is older than PodLifetime - ReplaceMargin:
	// the margin is a drain deadline plus a warm, with room for a few missed ticks (docs/adr/0084 §9).
	PodLifetime   = 12 * time.Hour
	ReplaceMargin = 30 * time.Minute
)

// CrashEntryPrefix starts the text of every crash entry core appends for a CRASHED pod: a system entry from
// "fleet", which is never streamed to the agent. They are counted by prefix, so the marshalled form is fixed.
const CrashEntryPrefix = `{"sdk":"pod_crashed"`

// CrashEntry is the text of a crash entry.
func CrashEntry(reason string) string {
	b, _ := json.Marshal(struct {
		SDK    string `json:"sdk"`
		Reason string `json:"reason"`
	}{"pod_crashed", reason})
	return string(b)
}

// crashCount is the crash entries of the last CrashWindow of the session s.
const crashCount = `(SELECT count(*) FROM transcript c WHERE c.session_id = s.id AND c."from" = 'fleet' AND c.type = 'system'
	AND c.text LIKE '{"sdk":"pod_crashed"%' AND c.created_at > now() - interval '1 hour')`

// CrashesInWindow counts a character's crash entries of the last hour.
func (s *Store) CrashesInWindow(ctx context.Context, id string) (int, error) {
	var n int
	if err := s.pool.QueryRow(ctx, `SELECT `+crashCount+` FROM sessions s WHERE s.id = $1`, id).Scan(&n); err != nil {
		return 0, fmt.Errorf("crashes in window: %w", err)
	}
	return n, nil
}

// ListRewarmStanding is every started character with no live pod whose re-warm is due (docs/adr/0084 §3): its
// restart_after (NULL is due) plus a back-off that doubles per crash entry of the last hour has passed, and it
// has not crashed MaxCrashes times in that hour. A stopped row is never listed.
func (s *Store) ListRewarmStanding(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT s.id::text FROM sessions s
		CROSS JOIN LATERAL (SELECT `+crashCount+` AS n) c
		WHERE s.lifecycle = 'standing' AND s.stopped_at IS NULL AND s.archived_at IS NULL AND s.swept_at IS NULL
		  AND COALESCE(s.pod_phase, '') <> ALL($1)
		  AND c.n < $3
		  AND COALESCE(s.restart_after, '-infinity') + CASE WHEN c.n + s.warm_failures = 0 THEN interval '0'
		        ELSE make_interval(secs => LEAST($2::float8 * power(2, LEAST(c.n + s.warm_failures, 20) - 1), $4::float8)) END <= now()`,
		livePhases, RewarmBackoff.Seconds(), MaxCrashes, MaxBackoff.Seconds())
	if err != nil {
		return nil, fmt.Errorf("list rewarm standing: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// DeferRestart stamps a character's re-warm clock after a warm that failed, and counts the failure: it backs the
// re-warm off like a crash does (docs/adr/0084 §3), whether the provisioner or core refused the pod.
func (s *Store) DeferRestart(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `UPDATE sessions SET restart_after = now(), warm_failures = warm_failures + 1 WHERE id = $1 AND lifecycle = 'standing'`, id)
	if err != nil {
		return fmt.Errorf("defer restart: %w", err)
	}
	return nil
}

// WarmSucceeded clears a character's failed-warm count.
func (s *Store) WarmSucceeded(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `UPDATE sessions SET warm_failures = 0 WHERE id = $1 AND lifecycle = 'standing' AND warm_failures <> 0`, id)
	if err != nil {
		return fmt.Errorf("warm succeeded: %w", err)
	}
	return nil
}

// EndDrain lets intake resume on a character whose drain will not end in a new pod (docs/adr/0084 §3).
func (s *Store) EndDrain(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `UPDATE sessions SET drain_started_at = NULL WHERE id = $1 AND lifecycle = 'standing' AND drain_started_at IS NOT NULL`, id)
	if err != nil {
		return fmt.Errorf("end drain: %w", err)
	}
	return nil
}

// CharacterIdle is true when nothing of the character is in flight: no turn running, no turn-starting entry waiting
// at or above a thread's cursor, and no open decision (question, permission, plan or card). A roll then loses nothing.
func (s *Store) CharacterIdle(ctx context.Context, id string) (bool, error) {
	running, err := s.RunningThreads(ctx, id)
	if err != nil || len(running) > 0 {
		return false, err
	}
	if _, waiting, err := s.ResumeFrom(ctx, id); err != nil || waiting {
		return false, err
	}
	var open bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM decisions WHERE session_id = $1 AND state = 'open')`, id).Scan(&open); err != nil {
		return false, fmt.Errorf("character idle: %w", err)
	}
	return !open, nil
}

// Draining reports whether a re-pin has stopped intake on the character's threads (docs/adr/0084 §3).
func (s *Store) Draining(ctx context.Context, id string) (bool, error) {
	var d bool
	if err := s.pool.QueryRow(ctx, `SELECT drain_started_at IS NOT NULL FROM sessions WHERE id = $1`, id).Scan(&d); err != nil {
		return false, fmt.Errorf("draining: %w", err)
	}
	return d, nil
}

// Drain stops intake on every thread of a started character and returns when it began, which a later call keeps.
func (s *Store) Drain(ctx context.Context, id string) (time.Time, error) {
	var since time.Time
	err := s.pool.QueryRow(ctx, `UPDATE sessions SET drain_started_at = COALESCE(drain_started_at, now())
		WHERE id = $1 AND lifecycle = 'standing' AND stopped_at IS NULL RETURNING drain_started_at`, id).Scan(&since)
	if err != nil {
		return since, fmt.Errorf("drain: %w", err)
	}
	return since, nil
}

// Repin moves a character to sha and ends its drain (docs/adr/0084 §3).
func (s *Store) Repin(ctx context.Context, id, sha string) error {
	_, err := s.pool.Exec(ctx, `UPDATE sessions SET definition_sha = $2, drain_started_at = NULL, updated_at = now()
		WHERE id = $1 AND lifecycle = 'standing'`, id, sha)
	if err != nil {
		return fmt.Errorf("repin: %w", err)
	}
	return nil
}

// StandingRow is a started character, for the release roll (docs/adr/0084 A12).
type StandingRow struct {
	ID string
	// Phase is the pod phase on the row. Only POD_PHASE_RUNNING is a pod that is up and built: in the phases before
	// it the row still carries the previous pod's release, and a warm is under way.
	Phase string
	// Draining: intake is stopped on the character's threads, and a roll that core did not finish must end it.
	Draining bool
	// Release is the fleet release that built the live pod (sessions.fleet_version), "" when unknown.
	Release string
	// LastActive is the character's last transcript activity, NULL when it never had any. A roll waits RollQuiet.
	LastActive *time.Time
	// PodStarted is when the live pod was created (SetPodImages), NULL when the row has no recorded start. The roll
	// spaces itself off this clock rather than off core's memory (RollSpacing).
	PodStarted *time.Time
}

const standingRowCols = `SELECT id::text, COALESCE(pod_phase, ''), drain_started_at IS NOT NULL, COALESCE(fleet_version, ''),
	last_active_at, pod_started_at FROM sessions
	WHERE lifecycle = 'standing' AND stopped_at IS NULL AND archived_at IS NULL AND swept_at IS NULL`

func scanStandingRow(r pgx.CollectableRow) (StandingRow, error) {
	var c StandingRow
	err := r.Scan(&c.ID, &c.Phase, &c.Draining, &c.Release, &c.LastActive, &c.PodStarted)
	return c, err
}

// StandingRows lists the started (not stopped, not archived) characters. A swept one is left out as in
// ListRewarmStanding: it never gets a pod again, and rollStanding rolls nothing while a listed pod is not up.
func (s *Store) StandingRows(ctx context.Context) ([]StandingRow, error) {
	rows, err := s.pool.Query(ctx, standingRowCols)
	if err != nil {
		return nil, fmt.Errorf("standing rows: %w", err)
	}
	return pgx.CollectRows(rows, scanStandingRow)
}

// StandingRowOf re-reads one character's row: a drain is not instant, and the pod can change under a roll.
func (s *Store) StandingRowOf(ctx context.Context, id string) (StandingRow, error) {
	rows, err := s.pool.Query(ctx, standingRowCols+` AND id = $1`, id)
	if err != nil {
		return StandingRow{}, fmt.Errorf("standing row: %w", err)
	}
	got, err := pgx.CollectRows(rows, scanStandingRow)
	if err != nil {
		return StandingRow{}, fmt.Errorf("standing row: %w", err)
	}
	if len(got) == 0 {
		return StandingRow{}, fmt.Errorf("standing row: %w", pgx.ErrNoRows)
	}
	return got[0], nil
}

// SetAlert wires the owner notification: a stalled start, a refused re-pin, a revoked character.
func (l *Loop) SetAlert(f func(ctx context.Context, sessionID, summary string)) { l.alert = f }

// alertOnce tells the owner once per (session, key) until it is forgotten: the sweep runs every tick.
func (l *Loop) alertOnce(ctx context.Context, id, key, summary string) {
	if l.alerted[id][key] {
		return
	}
	if l.alerted[id] == nil {
		l.alerted[id] = map[string]bool{}
	}
	l.alerted[id][key] = true
	slog.Warn("sessions loop: "+summary, "sessionId", id)
	if l.alert != nil {
		l.alert(ctx, id, summary)
	}
}

// SetAutoRoll turns on the release roll (docs/adr/0084 amendment A12): a started character whose live pod was built
// by a release other than release is replaced through a drain once it is idle. Call before Run. Unset or "", no pod
// is rolled for its release, but a leftover drain is still ended.
func (l *Loop) SetAutoRoll(release string) { l.release = release }

// rollRecord is the rolls made for one release: rel, and how many (n). The spacing is not here: it reads the pod's
// own clock, so a core restart does not shorten it.
type rollRecord struct {
	rel string
	n   int
}

const (
	// MaxRolls bounds the rolls of one character per release: a provisioner behind core still builds pods of the
	// older release, and each roll would only repeat that. In memory only, so a core restart forgets it.
	MaxRolls = 3
	// RollSpacing is how long a pod must have been up before a roll replaces it, and RollQuiet how long the
	// character must have been silent. A roll in between loses the pod that was answering the owner.
	RollSpacing = 10 * time.Minute
	RollQuiet   = 10 * time.Minute
)

// staleIdle reports whether r's live pod is from another release than core's, the guard allows a roll (fewer than
// MaxRolls for this release), the pod has been up RollSpacing and the character quiet RollQuiet, it is not
// crash-looping, and it is idle. Unknown (no recorded release) is not stale.
func (l *Loop) staleIdle(ctx context.Context, r StandingRow) bool {
	if l.release == "" || r.Phase != "POD_PHASE_RUNNING" || r.Release == "" || r.Release == l.release {
		return false
	}
	if g := l.rolled[r.ID]; g.rel == l.release && g.n >= MaxRolls {
		return false
	}
	// Spacing reads the pod's own clock: a core restart is not always a release, and memory would forget that this
	// pod was rolled a moment ago. A row with no recorded start is old enough.
	if r.PodStarted != nil && time.Since(*r.PodStarted) < RollSpacing {
		return false
	}
	if r.LastActive != nil && time.Since(*r.LastActive) < RollQuiet {
		return false
	}
	// The re-warm skips a character at MaxCrashes, so tearing its pod down here would leave it down.
	if n, err := l.sessions.CrashesInWindow(ctx, r.ID); err != nil {
		slog.Warn("sessions loop: crash count failed, not rolling", "sessionId", r.ID, "error", err)
		return false
	} else if n >= MaxCrashes {
		return false
	}
	idle, err := l.sessions.CharacterIdle(ctx, r.ID)
	if err != nil {
		slog.Warn("sessions loop: idle check failed, not rolling", "sessionId", r.ID, "error", err)
		return false
	}
	if idle && l.afterIdle != nil {
		l.afterIdle()
	}
	return idle
}

// rollStanding replaces one idle character whose live pod was built by another release (docs/adr/0084 A12). A
// failure for one character never stops the others, and one tick rolls at most one: a release that turns out bad
// then takes down one character, not every character at once.
func (l *Loop) rollStanding(ctx context.Context) {
	rows, err := l.sessions.StandingRows(ctx)
	if err != nil {
		slog.Error("sessions loop: standing rows failed", "error", err)
		return
	}
	// A roll core did not finish must not hold intake, whatever else this tick does with the other rows.
	for _, r := range rows {
		if r.Draining {
			l.endDrain(ctx, r.ID)
		}
	}
	// Nothing is rolled while a started character's pod is not up: it is warming, and a roll now would tear down a
	// pod that is still being built, or empty the whole fleet of characters on one bad release.
	for _, r := range rows {
		if r.Phase != "POD_PHASE_RUNNING" {
			return
		}
	}
	for _, r := range rows {
		// The pass above ended this row's leftover drain; the next tick may roll the character.
		if r.Draining || !l.staleIdle(ctx, r) {
			continue
		}
		if _, err := l.sessions.Drain(ctx, r.ID); err != nil {
			slog.Warn("sessions loop: drain failed", "sessionId", r.ID, "error", err)
			continue
		}
		// Intake is stopped now; a message that landed since the idle check has no turn yet, so RunningThreads
		// cannot see it. Not idle: keep the pod, resume intake, and let the next tick decide again.
		if idle, err := l.sessions.CharacterIdle(ctx, r.ID); err != nil || !idle {
			slog.Info("sessions loop: character no longer idle, not rolling", "sessionId", r.ID, "error", err)
			l.endDrain(ctx, r.ID)
			continue
		}
		// Re-read after the drain: a message may have started the new pod since the rows were read, and tearing that
		// pod down would leave the character without one. Only a pod that is still up, still on the stale release,
		// is replaced — otherwise this tick ends the drain and leaves the character alone.
		now, err := l.sessions.StandingRowOf(ctx, r.ID)
		if err != nil {
			slog.Warn("sessions loop: standing row re-read failed, not rolling", "sessionId", r.ID, "error", err)
			l.endDrain(ctx, r.ID)
			continue
		}
		if now.Phase != "POD_PHASE_RUNNING" || now.Release != r.Release {
			slog.Info("sessions loop: a new pod is already starting, not rolling", "sessionId", r.ID)
			l.endDrain(ctx, r.ID)
			continue
		}
		if err := l.provisioner.TearDownWorker(ctx, r.ID); err != nil {
			slog.Warn("sessions loop: roll teardown failed", "sessionId", r.ID, "error", err)
			l.endDrain(ctx, r.ID)
			continue
		}
		// Never ClearLease here: a message may already have started the new pod, and clearing its lease would strip
		// it — the next warm rotates the lease anyway. False is fine: the provisioner has already reported the pod
		// gone, or that warm has already written the new phase.
		if _, err := l.sessions.SetPodPhaseIf(ctx, r.ID, &r.Phase, "POD_PHASE_TERMINATED", "replaced by the new release"); err != nil {
			slog.Error("sessions loop: roll phase failed", "sessionId", r.ID, "error", err)
		}
		l.endDrain(ctx, r.ID)
		g := l.rolled[r.ID]
		if g.rel != l.release {
			g = rollRecord{rel: l.release}
		}
		l.rolled[r.ID] = rollRecord{rel: l.release, n: g.n + 1}
		slog.Info("sessions loop: rolled an idle character onto the new release", "sessionId", r.ID, "from", r.Release, "to", l.release)
		// One character per tick.
		return
	}
}

// drainEndTimeout bounds the EndDrain of a tick that is being cancelled (shutdown).
const drainEndTimeout = 5 * time.Second

// endDrain resumes intake on a character whose drain will not end in a new pod. Logged rather than propagated: the
// next tick ends it again.
func (l *Loop) endDrain(ctx context.Context, id string) {
	// WithoutCancel: a shutdown cancels the tick, and the drain must not outlive it into the next core.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), drainEndTimeout)
	defer cancel()
	if err := l.sessions.EndDrain(ctx, id); err != nil {
		slog.Error("sessions loop: ending a drain failed", "sessionId", id, "error", err)
	}
}

// keepStanding is docs/adr/0084 §3 and A12: a started character whose live pod was built by another release is
// rolled onto this one, and a started character without a pod is warmed again. Runs before the sweeps, so a pod the
// roll or a drain tears down is re-warmed on the same tick.
func (l *Loop) keepStanding(ctx context.Context) {
	f := l.rewarm.Load()
	if f == nil {
		return
	}
	l.rollStanding(ctx)
	ids, err := l.sessions.ListRewarmStanding(ctx)
	if err != nil {
		slog.Error("sessions loop: list standing rewarm failed", "error", err)
		return
	}
	for _, id := range ids {
		if err := (*f)(ctx, id); err != nil {
			slog.Warn("sessions loop: standing re-warm failed", "sessionId", id, "error", err)
			if err := l.sessions.DeferRestart(ctx, id); err != nil {
				slog.Error("sessions loop: deferring a standing re-warm failed", "sessionId", id, "error", err)
			}
			continue
		}
		if err := l.sessions.WarmSucceeded(ctx, id); err != nil {
			slog.Error("sessions loop: clearing a standing warm failure count failed", "sessionId", id, "error", err)
		}
		slog.Info("sessions loop: re-warmed a standing character", "sessionId", id)
	}
}

// stalledStanding alerts for a character whose pod came up and said nothing, once per stall: it is not torn down.
func (l *Loop) stalledStanding(ctx context.Context) {
	ids, err := l.sessions.ListStalledStandingIDs(ctx, l.startupStall)
	if err != nil {
		slog.Error("sessions loop: list stalled characters failed", "error", err)
		return
	}
	stalled := map[string]bool{}
	for _, id := range ids {
		stalled[id] = true
		l.alertOnce(ctx, id, "stall", "pod started but never produced any output; a character is not torn down for it")
	}
	// The stall is over (output arrived, or the pod changed): the next one alerts again.
	for id, m := range l.alerted {
		if !stalled[id] {
			delete(m, "stall")
		}
	}
}

// RestartSeq is the highest transcript seq when Start last resumed the character, -1 when it never has. A Stop's abort
// in main at or below it targeted an earlier pod (docs/adr/0084 amendment A4).
func (s *Store) RestartSeq(ctx context.Context, id string) (int64, error) {
	var seq *int64
	if err := s.pool.QueryRow(ctx, `SELECT restart_seq FROM sessions WHERE id = $1`, id).Scan(&seq); err != nil {
		return -1, fmt.Errorf("restart seq: %w", err)
	}
	if seq == nil {
		return -1, nil
	}
	return *seq, nil
}
