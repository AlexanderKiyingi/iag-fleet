-- 0072: what a trip is for. Fleet runs the company's transport, not only
-- deliveries: staff runs, internal and non-product haulage, and moving plant
-- such as tractors and haulers. Until now only free-text `purpose` told them
-- apart, so no report could separate them.
--
--   staff      people: staff transport, site visits, airport runs
--   delivery   goods to a customer (a sales order, a shipment, a POD)
--   goods      internal or non-product haulage (materials, supplies, returns)
--   equipment  moving plant or other assets
--   other      anything else, and every trip nobody has classified yet
--
-- `purpose` stays as the free-text note.
--
-- An empty kind is never stored. A trigger fills it in:
--   * INSERT with '' (the telemetry trip detector, the detect-trips job, the
--     admin import, any client that predates this column) → 'other';
--   * UPDATE with '' (a PUT from a client that does not send kind) keeps the
--     stored kind, so an old client cannot reset a classified trip.
-- The API rejects any other unknown value before it reaches the CHECK.
--
-- Additive and re-runnable. Never edit this file once applied; add a new one.

ALTER TABLE trips ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'other';

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conname = 'trips_kind_check'
           AND conrelid = 'trips'::regclass
    ) THEN
        ALTER TABLE trips ADD CONSTRAINT trips_kind_check
            CHECK (kind IN ('staff', 'delivery', 'goods', 'equipment', 'other'));
    END IF;
END $$;

CREATE INDEX IF NOT EXISTS trips_kind_idx ON trips (kind);

-- ── Backfill ────────────────────────────────────────────────────────────────
-- A trip with a proof of delivery, or one linked to a sales order, was a
-- delivery. Everything else stays 'other' for people to correct. Only
-- unclassified trips are touched, so a re-run never overrides a person's
-- choice. The 0050 touch trigger is paused: classifying old rows is not an edit.

ALTER TABLE trips DISABLE TRIGGER trips_touch;

UPDATE trips t
   SET kind = 'delivery'
 WHERE t.kind = 'other'
   AND (
        COALESCE(t.sales_order_ref, '') <> ''
     OR EXISTS (SELECT 1 FROM trip_pods p WHERE p.trip_id = t.id)
   );

ALTER TABLE trips ENABLE TRIGGER trips_touch;

-- ── Fill-in trigger ─────────────────────────────────────────────────────────

CREATE OR REPLACE FUNCTION trips_kind_fill() RETURNS trigger AS $$
BEGIN
    NEW.kind := lower(btrim(COALESCE(NEW.kind, '')));
    IF NEW.kind = '' THEN
        IF TG_OP = 'UPDATE' THEN
            NEW.kind := OLD.kind;
        ELSE
            NEW.kind := 'other';
        END IF;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trips_kind_fill ON trips;
CREATE TRIGGER trips_kind_fill
    BEFORE INSERT OR UPDATE ON trips
    FOR EACH ROW EXECUTE FUNCTION trips_kind_fill();
