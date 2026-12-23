package sessions

import (
	"context"
	"fmt"
	"time"
)

// Run is a session that is live now, with what its transcript and decisions say about it (docs/adr/0082, amendment
// 2026-12-12). Every field is derived on read; nothing here is stored a second time.
type Run struct {
	Session
	// TurnStartedAt is the first entry above the last end of a turn; nil when none runs.
	TurnStartedAt *time.Time
	// AskedAt is the oldest open decision the run may still wait on.
	AskedAt *time.Time
	// LastCall is nil before the run's first tool call.
	LastCall *ToolCall
}

// ToolCall is one tool call as its name and outcome. The input and the output never leave the database.
type ToolCall struct {
	Tool      string
	StartedAt time.Time
	// EndedAt and Failed are nil until the result is in the transcript. Failed alone is nil when the row does not say.
	EndedAt *time.Time
	Failed  *bool
}

// liveRuns reads the head of a call and of its result as toolCallRow and toolResultRow (worker/src/session.ts) write them: {"id","tool",...} and
// {"toolUseId","isError",...}. Only the head: an input or an output can be megabytes, and text::jsonb fails the whole
// query on one bad row.
const liveRuns = `SELECT ` + selectCols + `, turn.at, asked.at, call.tool, call.at, done.at, done.failed
	FROM sessions s
	LEFT JOIN LATERAL (SELECT COALESCE(MAX(r.seq), -1) AS seq FROM transcript r
		WHERE r.session_id = s.id AND r.type = 'result') res ON true
	LEFT JOIN LATERAL (SELECT GREATEST(res.seq, MAX(i.seq)) AS seq FROM transcript i
		WHERE i.session_id = s.id AND i.seq > res.seq AND i.type = 'interrupt') ended ON true
	LEFT JOIN LATERAL (SELECT t.created_at AS at FROM transcript t
		WHERE t.session_id = s.id AND t.seq > ended.seq ORDER BY t.seq LIMIT 1) turn ON true
	LEFT JOIN LATERAL (SELECT MIN(d.created_at) AS at FROM decisions d
		WHERE d.session_id = s.id AND d.state = 'open' AND (` + endedDecision + `) IS NOT TRUE) asked ON true
	LEFT JOIN LATERAL (SELECT c.seq, c.created_at AS at,
			substring(left(c.text, 400) from '^\{"id":"([^"]*)"') AS id,
			substring(left(c.text, 400) from '^\{"id":"[^"]*","tool":"([^"]*)"') AS tool
		FROM transcript c WHERE c.session_id = s.id AND c.type = 'assistant' AND left(c.text, 7) = '{"id":"'
		ORDER BY c.seq DESC LIMIT 1) call ON true
	LEFT JOIN LATERAL (SELECT o.created_at AS at,
			substring(left(o.text, 400) from '^\{"toolUseId":"[^"]*","isError":(true|false)') = 'true' AS failed
		FROM transcript o WHERE o.session_id = s.id AND o.seq > call.seq AND o.type = 'user'
		  AND starts_with(left(o.text, 400), '{"toolUseId":"' || call.id || '"')
		ORDER BY o.seq LIMIT 1) done ON true
	WHERE s.archived_at IS NULL
	  AND (s.pod_phase = ANY($1) OR s.queued_at IS NOT NULL OR (` + parkedWhere + `))
	ORDER BY s.created_at, s.id`

// LiveRuns is every run that holds a pod, waits for one, or is parked on a decision, oldest first.
func (s *Store) LiveRuns(ctx context.Context) ([]Run, error) {
	// livePhases twice: parkedWhere fixes it as $2.
	rows, err := s.pool.Query(ctx, liveRuns, livePhases, livePhases)
	if err != nil {
		return nil, fmt.Errorf("live runs: %w", err)
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		var r Run
		var tool *string
		var calledAt *time.Time
		var c ToolCall
		t, err := scanSession(rows, &r.TurnStartedAt, &r.AskedAt, &tool, &calledAt, &c.EndedAt, &c.Failed)
		if err != nil {
			return nil, fmt.Errorf("live runs: %w", err)
		}
		r.Session = *t
		if tool != nil && calledAt != nil {
			c.Tool, c.StartedAt = *tool, *calledAt
			r.LastCall = &c
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
