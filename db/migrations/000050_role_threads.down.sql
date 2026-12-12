DO $$
BEGIN
  FOR i IN 1..20 LOOP
    BEGIN
      SET LOCAL lock_timeout = '3s';
      DROP INDEX sessions_open_role_thread_idx;
      ALTER TABLE sessions DROP CONSTRAINT sessions_agent_fields_definition_only;
      -- NOT VALID: a role row may still exist, and the down only has to stop new ones.
      ALTER TABLE sessions ADD CONSTRAINT sessions_agent_fields_definition_only CHECK (
        definition_name IS NOT NULL
        OR (owner IS NULL AND visibility IS NULL AND invoker IS NULL
            AND interaction IS NULL AND lifecycle IS NULL AND thread_key IS NULL)
      ) NOT VALID;
      RETURN;
    EXCEPTION WHEN lock_not_available OR deadlock_detected THEN
      IF i = 20 THEN RAISE; END IF;
      PERFORM pg_sleep(0.5);
    END;
  END LOOP;
END $$;
