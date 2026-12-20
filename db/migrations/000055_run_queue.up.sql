-- docs/adr/0092 §4: a run that is accepted but not started is a session row with no pod, its input and its queue
-- state on the row. All nullable: every existing row is a run that started (or a console session), which has none
-- of these. queued_at stays on a run that ended while it waited and is cleared only when a run starts.
ALTER TABLE sessions
  ADD COLUMN queued_at    timestamptz,
  ADD COLUMN queued_input text,
  ADD COLUMN end_reason   text,
  ADD COLUMN issue        integer,
  ADD COLUMN client_ref   text;

-- The waiting list is read oldest first and only ever for the runs that wait: a partial index keeps it off the
-- whole table.
CREATE INDEX sessions_queued_at_idx ON sessions (queued_at) WHERE queued_at IS NOT NULL;
