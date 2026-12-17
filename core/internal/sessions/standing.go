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

// keepStanding is docs/adr/0084 §3: a started character without a pod is warmed again, and its pin follows its
// definition. Runs before the sweeps, so a drain that tears a pod down re-warms it on the same tick.
func (l *Loop) keepStanding(ctx context.Context) {
	f := l.rewarm.Load()
	if f == nil {
		return
	}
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
