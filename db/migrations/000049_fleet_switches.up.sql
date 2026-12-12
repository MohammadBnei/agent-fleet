-- Owner-flippable fleet switches (docs/adr/0091 §2, owner ruling 2026-12-12). One row per named switch; a name with
-- no row is at its default, which core owns. First user: infra_write (default on).
CREATE TABLE fleet_switches (
  name   TEXT PRIMARY KEY,
  on_    BOOLEAN NOT NULL,
  set_by TEXT NOT NULL,
  set_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
