-- 0077: units of measure (plan: docs/planning/UNITS_OF_MEASURE_PLAN.md, phase 8).
--
-- 1. Parts stock and reorder point can hold fractions (a litre of oil, 2.5 m of
--    hose). INTEGER -> NUMERIC(18,3) keeps every existing value exactly. The
--    guard makes a re-run a no-op.
-- 2. parts.uom is the part's unit of measure, copied from Finance's item when
--    the part follows it. '' means not set yet (shown as "pc" by the screens).
-- 3. Vehicles show distance in km or mi and fuel in L or gal. Stored data stays
--    in km and L; these two columns only say how a vehicle's screens read and
--    which unit an entry without one is meant in. Default is km and L; '' (a writer that
--    does not know the columns) reads as km and L too.
-- 4. A tracker's fuel reading is either a percentage of the tank or litres.
--    '' keeps today's behaviour (a percentage, turned into litres only when the
--    tank size is known).
--
-- Additive and re-runnable. Never edit this file once applied; add a new one.

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.columns
                WHERE table_schema = current_schema() AND table_name = 'parts'
                  AND column_name = 'stock' AND data_type = 'integer') THEN
        ALTER TABLE parts ALTER COLUMN stock TYPE NUMERIC(18,3);
    END IF;
    IF EXISTS (SELECT 1 FROM information_schema.columns
                WHERE table_schema = current_schema() AND table_name = 'parts'
                  AND column_name = 'reorder_point' AND data_type = 'integer') THEN
        ALTER TABLE parts ALTER COLUMN reorder_point TYPE NUMERIC(18,3);
    END IF;
END $$;

ALTER TABLE parts ADD COLUMN IF NOT EXISTS uom TEXT NOT NULL DEFAULT '';

ALTER TABLE vehicles ADD COLUMN IF NOT EXISTS meter_unit TEXT NOT NULL DEFAULT 'km'
    CHECK (meter_unit IN ('', 'km', 'mi'));
ALTER TABLE vehicles ADD COLUMN IF NOT EXISTS fuel_unit TEXT NOT NULL DEFAULT 'L'
    CHECK (fuel_unit IN ('', 'L', 'gal'));

ALTER TABLE iot_devices ADD COLUMN IF NOT EXISTS fuel_level_unit TEXT NOT NULL DEFAULT ''
    CHECK (fuel_level_unit IN ('', 'pct', 'L'));
