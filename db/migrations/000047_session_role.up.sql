-- A role session (docs/adr/0091 §1, §7): its role, and the AgentSpec core built for it at create (protojson) with
-- its sha. Stored once, never recomputed, so a release that changes a preset moves no live session's sha.
-- NULL for a definition or console session. Columns only, no default, so no table rewrite. The ACCESS EXCLUSIVE lock
-- on sessions waits at most 3s per try (20 tries); if it still fails the version is dirty. Recovery:
-- migrate force 46, then run the migration again.
DO $$
BEGIN
  FOR i IN 1..20 LOOP
    BEGIN
      SET LOCAL lock_timeout = '3s';
      ALTER TABLE sessions
        ADD COLUMN role TEXT,
        ADD COLUMN agent_spec JSONB,
        ADD COLUMN agent_spec_sha TEXT;
      RETURN;
    EXCEPTION WHEN lock_not_available OR deadlock_detected THEN
      IF i = 20 THEN RAISE; END IF;
      PERFORM pg_sleep(0.5);
    END;
  END LOOP;
END $$;
