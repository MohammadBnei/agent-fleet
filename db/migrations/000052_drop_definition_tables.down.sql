-- Recreates the schema 000008, 000009 and 000043 built. DATA IS NOT RESTORED:
-- the rows are gone. The FK is re-added NOT VALID, because any session row
-- that kept its definition_name/sha now has no agent_definitions row to point
-- at (new inserts are still checked).
CREATE TABLE agent_definitions (
  name       TEXT        NOT NULL,
  sha        TEXT        NOT NULL,
  spec       JSONB,
  effective  JSONB,
  valid      BOOLEAN     NOT NULL,
  error      TEXT,
  synced_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (name, sha),
  CONSTRAINT agent_definitions_valid_error CHECK (valid = (error IS NULL)),
  CONSTRAINT agent_definitions_valid_effective CHECK (NOT valid OR effective IS NOT NULL)
);
CREATE TABLE definition_model_overrides (
  definition_name TEXT PRIMARY KEY,
  model           TEXT NOT NULL CHECK (model <> ''),
  set_by          TEXT NOT NULL,
  set_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE sessions
  ADD COLUMN profile_lease_id UUID,
  ADD CONSTRAINT sessions_profile_lease_definition_only CHECK (definition_name IS NOT NULL OR profile_lease_id IS NULL),
  ADD CONSTRAINT sessions_definition_fk FOREIGN KEY (definition_name, definition_sha)
      REFERENCES agent_definitions (name, sha) NOT VALID;
