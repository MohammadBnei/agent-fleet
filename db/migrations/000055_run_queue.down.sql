DROP INDEX sessions_queued_at_idx;
ALTER TABLE sessions
  DROP COLUMN queued_at,
  DROP COLUMN queued_input,
  DROP COLUMN end_reason,
  DROP COLUMN issue,
  DROP COLUMN client_ref;
