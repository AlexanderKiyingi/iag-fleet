-- 0075: vehicle cost rates, for charging departments for vehicle use.
--
-- A rate prices a trip: distance x per_km + days x per_day. A rate with a
-- category applies to that category's vehicles; a rate with no category is the
-- default for every other vehicle. Rates run for a period and are closed, not
-- deleted, so past charges can still be explained.
--
-- Two open rates for the same category (or two open default rates) may not
-- cover the same day: the trigger below refuses it, so "what did this trip
-- cost" has one answer.
--
-- Additive and re-runnable. Never edit this file once applied; add a new one.

CREATE TABLE IF NOT EXISTS vehicle_cost_rates (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name         TEXT NOT NULL,
    category_id  UUID REFERENCES vehicle_categories (id),
    per_km       DOUBLE PRECISION NOT NULL DEFAULT 0,
    per_day      DOUBLE PRECISION NOT NULL DEFAULT 0,
    currency     TEXT NOT NULL DEFAULT 'UGX',
    starts_on    DATE NOT NULL,
    ends_on      DATE,
    status       TEXT NOT NULL DEFAULT 'open',
    notes        TEXT NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT vehicle_cost_rates_status_check  CHECK (status IN ('open', 'closed')),
    CONSTRAINT vehicle_cost_rates_amounts_check CHECK (per_km >= 0 AND per_day >= 0),
    CONSTRAINT vehicle_cost_rates_dates_check   CHECK (ends_on IS NULL OR ends_on >= starts_on)
);

CREATE INDEX IF NOT EXISTS vehicle_cost_rates_category_idx ON vehicle_cost_rates (category_id, starts_on);

DROP TRIGGER IF EXISTS vehicle_cost_rates_touch ON vehicle_cost_rates;
CREATE TRIGGER vehicle_cost_rates_touch BEFORE INSERT OR UPDATE ON vehicle_cost_rates
    FOR EACH ROW EXECUTE FUNCTION touch_row();

CREATE OR REPLACE FUNCTION vehicle_cost_rates_no_overlap() RETURNS trigger AS $$
DECLARE
    clash RECORD;
BEGIN
    IF NEW.status <> 'open' THEN
        RETURN NEW;
    END IF;
    SELECT r.name, r.starts_on, r.ends_on INTO clash
      FROM vehicle_cost_rates r
     WHERE r.id <> NEW.id
       AND r.status = 'open'
       AND r.category_id IS NOT DISTINCT FROM NEW.category_id
       AND daterange(r.starts_on, COALESCE(r.ends_on, 'infinity'::date), '[]')
        && daterange(NEW.starts_on, COALESCE(NEW.ends_on, 'infinity'::date), '[]')
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION 'rate "%" already covers these dates (% to %); close it or end it first',
            clash.name, clash.starts_on, COALESCE(clash.ends_on::text, 'open-ended')
            USING ERRCODE = 'exclusion_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS vehicle_cost_rates_no_overlap ON vehicle_cost_rates;
CREATE TRIGGER vehicle_cost_rates_no_overlap
    BEFORE INSERT OR UPDATE ON vehicle_cost_rates
    FOR EACH ROW EXECUTE FUNCTION vehicle_cost_rates_no_overlap();
