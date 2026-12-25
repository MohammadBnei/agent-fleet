-- A character row's model (docs/adr/0091 amendment 2026-12-25): empty is the role's default. Changed with UpdateCharacter and
-- taken at the next Start, so the owner moves it without a release.
ALTER TABLE characters ADD COLUMN IF NOT EXISTS model TEXT NOT NULL DEFAULT '';
