-- A character as a row (docs/adr/0091 step 6b-2): a name on a role and a repo, with the prompt appended to the role's
-- preset and an optional persona (protojson of CharacterPersona). The memory repo is derived from the name by the
-- provisioner, so the table has no column for it. sessions.character names the row a standing session runs.
-- The ACCESS EXCLUSIVE lock on sessions waits at most 3s per try (20 tries), as 000047; if it still fails the version
-- is dirty. Recovery: migrate force 50, then run the migration again.
CREATE TABLE IF NOT EXISTS characters (
  name       TEXT PRIMARY KEY,
  role       TEXT NOT NULL,
  repo       TEXT NOT NULL,
  prompt     TEXT NOT NULL DEFAULT '',
  persona    JSONB NOT NULL DEFAULT '{}',
  created_by TEXT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
DO $$
BEGIN
  FOR i IN 1..20 LOOP
    BEGIN
      SET LOCAL lock_timeout = '3s';
      ALTER TABLE sessions ADD COLUMN IF NOT EXISTS character TEXT;
      CREATE UNIQUE INDEX IF NOT EXISTS sessions_standing_character_idx ON sessions (character)
        WHERE character IS NOT NULL AND lifecycle = 'standing' AND archived_at IS NULL;
      RETURN;
    EXCEPTION WHEN lock_not_available OR deadlock_detected THEN
      IF i = 20 THEN RAISE; END IF;
      PERFORM pg_sleep(0.5);
    END;
  END LOOP;
END $$;
