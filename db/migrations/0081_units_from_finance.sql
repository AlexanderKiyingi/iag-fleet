-- 0081: vehicle and display units come from Finance's unit catalogue.
--
-- 0077 and 0079 pinned a vehicle's meter to km|mi, its fuel to L|gal and a
-- user's display choices to km|mi, L|gal with CHECK constraints. Finance owns
-- the unit list now (uom.Default() follows it) and a vehicle may read an hour
-- meter (any time unit) or a battery (any energy unit), so the API checks the
-- family against the live catalogue instead and the constraints go.
--
-- Lock behaviour (this runs before the API listens; the healthcheck gives it
-- 30 s):
--   * DROP CONSTRAINT is a catalogue change only, no rows are read or rewritten,
--     so the ACCESS EXCLUSIVE lock on vehicles / user_display_units is held for
--     microseconds. Waiting for the lock is the only risk (a long transaction
--     on vehicles), so each drop waits at most 3 s and retries up to 5 times
--     instead of queueing every vehicle read behind it.
--   * ADD COLUMN ... NOT NULL DEFAULT <constant> is also catalogue-only
--     (PostgreSQL 11+), no table rewrite.
--   * No type changes, no backfill, no new constraint is validated.
--
-- Constraints are found by what they check, not by their name, because
-- ADD COLUMN ... CHECK names them after the column and a rename or a copy of
-- the schema would break a hard-coded name. iot_devices.fuel_level_unit
-- (pct | L) is a tracker's reading mode, not a vehicle unit, and keeps its
-- check.
--
-- Additive and re-runnable. Never edit this file once applied; add a new one.

CREATE OR REPLACE FUNCTION pg_temp.drop_unit_checks(tbl regclass, cols text[]) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    c record;
    attempt int;
BEGIN
    FOR c IN
        SELECT con.conname
          FROM pg_constraint con
         WHERE con.conrelid = tbl
           AND con.contype = 'c'
           AND EXISTS (SELECT 1 FROM unnest(cols) AS col WHERE pg_get_constraintdef(con.oid) ~ ('\m' || col || '\M'))
    LOOP
        FOR attempt IN 1..5 LOOP
            BEGIN
                SET LOCAL lock_timeout = '3s';
                EXECUTE format('ALTER TABLE %s DROP CONSTRAINT IF EXISTS %I', tbl, c.conname);
                EXIT;
            EXCEPTION WHEN lock_not_available THEN
                IF attempt = 5 THEN RAISE; END IF;
                PERFORM pg_sleep(0.5);
            END;
        END LOOP;
    END LOOP;
END $$;

SELECT pg_temp.drop_unit_checks('vehicles', ARRAY['meter_unit', 'fuel_unit']);
SELECT pg_temp.drop_unit_checks('user_display_units', ARRAY['distance', 'fuel', 'economy']);

RESET lock_timeout;

-- Energy shown as kWh by default; its economy as kWh per 100 km.
ALTER TABLE user_display_units ADD COLUMN IF NOT EXISTS energy TEXT NOT NULL DEFAULT 'kWh';
ALTER TABLE user_display_units ADD COLUMN IF NOT EXISTS energy_economy TEXT NOT NULL DEFAULT 'kWh_per_100km';
