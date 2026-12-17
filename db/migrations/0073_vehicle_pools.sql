-- 0073: vehicle pools, and where a trip or a vehicle request came from.
--
-- Fleet owns the vehicles. Logistics and Distribution use them and plan their
-- own work on them. Fleet gives each team a pool: a set of vehicles for a
-- period. The team picks freely inside its pool; anything outside it is a
-- vehicle request Fleet approves (service_requests, below).
--
--   vehicle_pools         a pool: which team, which area, from when to when
--   vehicle_pool_members  which vehicle is in which pool, from when to when.
--                         A vehicle is in at most one open pool on any day
--                         (trigger below), so "whose is this van on Tuesday"
--                         has one answer.
--   trips.pool_id         the pool a trip's vehicle was taken from, when it was
--   trips.availability_override
--                         the note a Fleet planner gave to book a vehicle that
--                         was not free (in the workshop, or in another pool)
--   service_requests.*    which app and record asked (source_app/source_ref),
--                         what for (trip_kind), the load, and the trip Fleet
--                         created when it released the vehicle (trip_id)
--
-- Nothing is deleted: a pool is closed (status 'closed'), not removed, while
-- trips point at it.
--
-- Additive and re-runnable. Never edit this file once applied; add a new one.

CREATE TABLE IF NOT EXISTS vehicle_pools (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name        TEXT NOT NULL,
    team        TEXT NOT NULL,
    area        TEXT NOT NULL DEFAULT '',
    starts_on   DATE NOT NULL,
    ends_on     DATE,
    status      TEXT NOT NULL DEFAULT 'open',
    notes       TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT vehicle_pools_team_check   CHECK (team IN ('logistics', 'distribution', 'fleet', 'other')),
    CONSTRAINT vehicle_pools_status_check CHECK (status IN ('open', 'closed')),
    CONSTRAINT vehicle_pools_dates_check  CHECK (ends_on IS NULL OR ends_on >= starts_on)
);

CREATE INDEX IF NOT EXISTS vehicle_pools_team_idx ON vehicle_pools (team, status);

CREATE TABLE IF NOT EXISTS vehicle_pool_members (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    pool_id     UUID NOT NULL REFERENCES vehicle_pools (id),
    vehicle_id  UUID NOT NULL REFERENCES vehicles (id),
    starts_on   DATE NOT NULL,
    ends_on     DATE,
    notes       TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT vehicle_pool_members_dates_check CHECK (ends_on IS NULL OR ends_on >= starts_on)
);

CREATE INDEX IF NOT EXISTS vehicle_pool_members_vehicle_idx ON vehicle_pool_members (vehicle_id);
CREATE INDEX IF NOT EXISTS vehicle_pool_members_pool_idx    ON vehicle_pool_members (pool_id);

DROP TRIGGER IF EXISTS vehicle_pools_touch ON vehicle_pools;
CREATE TRIGGER vehicle_pools_touch BEFORE INSERT OR UPDATE ON vehicle_pools
    FOR EACH ROW EXECUTE FUNCTION touch_row();
DROP TRIGGER IF EXISTS vehicle_pool_members_touch ON vehicle_pool_members;
CREATE TRIGGER vehicle_pool_members_touch BEFORE INSERT OR UPDATE ON vehicle_pool_members
    FOR EACH ROW EXECUTE FUNCTION touch_row();

-- One open pool per vehicle per day. A trigger rather than an exclusion
-- constraint: that needs btree_gist, which this database may not have.
-- Members of closed pools don't count, so closing a pool frees its vehicles.
CREATE OR REPLACE FUNCTION vehicle_pool_members_no_overlap() RETURNS trigger AS $$
DECLARE
    clash RECORD;
BEGIN
    SELECT p.name, m.starts_on, m.ends_on INTO clash
      FROM vehicle_pool_members m
      JOIN vehicle_pools p ON p.id = m.pool_id
     WHERE m.vehicle_id = NEW.vehicle_id
       AND m.id <> NEW.id
       AND p.status = 'open'
       AND daterange(m.starts_on, COALESCE(m.ends_on, 'infinity'::date), '[]')
        && daterange(NEW.starts_on, COALESCE(NEW.ends_on, 'infinity'::date), '[]')
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION 'vehicle already in pool "%" from % to %',
            clash.name, clash.starts_on, COALESCE(clash.ends_on::text, 'open-ended')
            USING ERRCODE = 'exclusion_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS vehicle_pool_members_no_overlap ON vehicle_pool_members;
CREATE TRIGGER vehicle_pool_members_no_overlap
    BEFORE INSERT OR UPDATE ON vehicle_pool_members
    FOR EACH ROW EXECUTE FUNCTION vehicle_pool_members_no_overlap();

-- ── Trips ───────────────────────────────────────────────────────────────────
ALTER TABLE trips ADD COLUMN IF NOT EXISTS pool_id UUID REFERENCES vehicle_pools (id);
ALTER TABLE trips ADD COLUMN IF NOT EXISTS availability_override TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS trips_pool_id_idx ON trips (pool_id) WHERE pool_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS trips_vehicle_date_idx ON trips (vehicle_id, date);

-- ── Vehicle requests ────────────────────────────────────────────────────────
ALTER TABLE service_requests ADD COLUMN IF NOT EXISTS source_app    TEXT NOT NULL DEFAULT '';
ALTER TABLE service_requests ADD COLUMN IF NOT EXISTS source_ref    TEXT NOT NULL DEFAULT '';
ALTER TABLE service_requests ADD COLUMN IF NOT EXISTS trip_kind     TEXT NOT NULL DEFAULT '';
ALTER TABLE service_requests ADD COLUMN IF NOT EXISTS from_location TEXT NOT NULL DEFAULT '';
ALTER TABLE service_requests ADD COLUMN IF NOT EXISTS weight_kg     DOUBLE PRECISION;
ALTER TABLE service_requests ADD COLUMN IF NOT EXISTS packages      TEXT NOT NULL DEFAULT '';
ALTER TABLE service_requests ADD COLUMN IF NOT EXISTS trip_id       UUID REFERENCES trips (id);

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conname = 'service_requests_source_app_check'
           AND conrelid = 'service_requests'::regclass
    ) THEN
        ALTER TABLE service_requests ADD CONSTRAINT service_requests_source_app_check
            CHECK (source_app IN ('', 'fleet', 'logistics', 'distribution', 'other'));
    END IF;
END $$;

CREATE INDEX IF NOT EXISTS service_requests_source_idx
    ON service_requests (source_app, source_ref) WHERE source_ref <> '';
