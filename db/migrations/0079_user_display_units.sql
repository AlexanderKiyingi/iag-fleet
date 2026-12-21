-- 0079: per-user display units (plan: docs/planning/UNITS_OF_MEASURE_PLAN.md).
--
-- Fleet stores distance in km and fuel in L. These columns say how one user's
-- screens and exports SHOW them (Geotab/Samsara style): distance km|mi, fuel
-- volume L|gal, economy L_per_100km|km_per_L|mpg. A user with no row reads the
-- defaults (km, L, L_per_100km), so nothing changes until someone sets it.
-- Keyed by the platform JWT subject, like user_profiles.
--
-- Additive and re-runnable. Never edit this file once applied; add a new one.

CREATE TABLE IF NOT EXISTS user_display_units (
    user_id      TEXT PRIMARY KEY,
    distance     TEXT NOT NULL DEFAULT 'km' CHECK (distance IN ('km', 'mi')),
    fuel         TEXT NOT NULL DEFAULT 'L' CHECK (fuel IN ('L', 'gal')),
    economy      TEXT NOT NULL DEFAULT 'L_per_100km' CHECK (economy IN ('L_per_100km', 'km_per_L', 'mpg')),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
