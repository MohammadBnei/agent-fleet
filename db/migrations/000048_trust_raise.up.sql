-- docs/adr/0091 §4: the one raise. An alert-proposal session starts AB; the owner's approval card raises it to AC
-- (keeps the A mark: write access, hand-offs wake nothing). Exactly that one widening, and only inside a transaction that set fleet.trust_raise (set_config(..., true)),
-- which only core's raise path does. Every other widening still raises. Function body only: no lock on sessions.
CREATE OR REPLACE FUNCTION sessions_trust_set_narrow() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF OLD.trust_set = 'AB' AND NEW.trust_set = 'AC'
     AND coalesce(current_setting('fleet.trust_raise', true), '') = 'on' THEN
    RETURN NEW;
  END IF;
  IF translate(NEW.trust_set, OLD.trust_set, '') <> '' THEN
    RAISE EXCEPTION 'sessions.trust_set only narrows: % -> %', OLD.trust_set, NEW.trust_set;
  END IF;
  -- A is a taint, not a capability: dropping it would relabel an untrusted session as trusted.
  IF position('A' in OLD.trust_set) > 0 AND position('A' in NEW.trust_set) = 0 THEN
    RAISE EXCEPTION 'sessions.trust_set only narrows: % -> %', OLD.trust_set, NEW.trust_set;
  END IF;
  RETURN NEW;
END $$;
