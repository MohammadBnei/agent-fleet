DO $$
BEGIN
  FOR i IN 1..20 LOOP
    BEGIN
      SET LOCAL lock_timeout = '3s';
      DROP INDEX IF EXISTS sessions_standing_character_idx;
      ALTER TABLE sessions DROP COLUMN IF EXISTS character;
      RETURN;
    EXCEPTION WHEN lock_not_available OR deadlock_detected THEN
      IF i = 20 THEN RAISE; END IF;
      PERFORM pg_sleep(0.5);
    END;
  END LOOP;
END $$;
DROP TABLE IF EXISTS characters;
