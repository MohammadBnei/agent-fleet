-- The forge's one line for each repo (the voice's house, docs/adr/0091 amendment 2026-12-25). Written by the repos sync.
ALTER TABLE repos ADD COLUMN description text NOT NULL DEFAULT '';
