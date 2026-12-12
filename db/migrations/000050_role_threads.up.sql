-- A role thread (docs/adr/0091 §1, §6): a client's thread on (role, repo, key), with no definition. Two changes:
-- 1. sessions_agent_fields_definition_only let a session carry owner, invoker, lifecycle and thread_key only with a
--    definition; a role row carries them too. NOT VALID keeps the rule on every new row and skips the scan: no existing
--    row can break the wider rule.
-- 2. sessions_open_thread_idx (000015) keys on definition_name, so it never covers a role row (NULL is never equal in
--    a unique index). One open thread per (client, role, repo, key) is Open's resume target, as for a definition.
-- The ACCESS EXCLUSIVE locks on sessions wait at most 3s per try (20 tries), as 000047; if it still fails the version
-- is dirty. Recovery: migrate force 49, then run the migration again.
DO $$
BEGIN
  FOR i IN 1..20 LOOP
    BEGIN
      SET LOCAL lock_timeout = '3s';
      ALTER TABLE sessions DROP CONSTRAINT sessions_agent_fields_definition_only;
      ALTER TABLE sessions ADD CONSTRAINT sessions_agent_fields_definition_only CHECK (
        definition_name IS NOT NULL OR role IS NOT NULL
        OR (owner IS NULL AND visibility IS NULL AND invoker IS NULL
            AND interaction IS NULL AND lifecycle IS NULL AND thread_key IS NULL)
      ) NOT VALID;
      CREATE UNIQUE INDEX sessions_open_role_thread_idx ON sessions (invoker, role, repo, thread_key)
        WHERE definition_name IS NULL AND role IS NOT NULL AND archived_at IS NULL AND thread_key IS NOT NULL;
      RETURN;
    EXCEPTION WHEN lock_not_available OR deadlock_detected THEN
      IF i = 20 THEN RAISE; END IF;
      PERFORM pg_sleep(0.5);
    END;
  END LOOP;
END $$;
