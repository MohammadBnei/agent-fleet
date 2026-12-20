-- Data is not restored: the table comes back empty, in its shape after migration 39.
CREATE TABLE remediations (
  id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
  responder   text        NOT NULL,
  target      text        NOT NULL,
  action      text        NOT NULL CONSTRAINT remediations_action_check
                          CHECK (action IN ('restart', 'scale', 'delete_pod', 'sync_app')),
  params      jsonb       NOT NULL,
  state       text        NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'pulled', 'done', 'refused', 'lost')),
  outcome     jsonb,
  created_at  timestamptz NOT NULL DEFAULT now(),
  pulled_at   timestamptz,
  finished_at timestamptz
);
CREATE INDEX remediations_target_idx ON remediations (target, created_at);
CREATE INDEX remediations_responder_idx ON remediations (responder, created_at);
