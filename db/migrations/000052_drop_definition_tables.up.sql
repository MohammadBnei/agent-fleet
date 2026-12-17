-- docs/adr/0091 step 12: defined agents are retired and core (#605) no longer reads
-- or writes agent_definitions, definition_model_overrides or sessions.profile_lease_id.
--
-- Kept on purpose:
--   sessions.definition_name, sessions.definition_sha, their pair CHECK and
--   sessions_definition_no_lease: core still reads definition_name (it refuses
--   a row that has one as retired), so dropping it would turn old definition
--   sessions into plain repo sessions. definition_grants stays (grants store).
ALTER TABLE sessions
  DROP CONSTRAINT sessions_definition_fk,
  DROP CONSTRAINT sessions_profile_lease_definition_only,
  DROP COLUMN profile_lease_id;
DROP TABLE agent_definitions;
DROP TABLE definition_model_overrides;
