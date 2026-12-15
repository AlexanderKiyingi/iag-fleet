-- 0069: the Logistics desk's own records — last-mile shipments, named
-- routes, the lane rate card, notes, and per-shipment documents — and the
-- POD's link to the shipment it closes.
--
-- The Logistics app books last-mile shipments and named routes, and until now
-- no platform service stored them: the app fell back to the legacy Go API,
-- which the platform session cannot authenticate to, so in production every
-- shipment and route save failed and every read came back empty. They live
-- here because everything they point at already does: carriers, vehicles,
-- drivers, trips, cargo, and proof of delivery.
--
-- Vehicle, driver, carrier and route on a shipment are the plate / name the
-- desk picks, as text, like cargo's `transporter`: a shipment typed against a
-- truck that later leaves the register is still a shipment.
--
-- trip_pods gains `shipment_ref` (first written as 0059 on
-- feat/trip-pod-shipment-ref, never merged, number since taken) and loses
-- NOT NULL on trip_id: a last-mile delivery made by a carrier has no Fleet
-- trip, and a POD needs either a trip or a shipment.
--
-- Same rules as 0044/0049/0057: additive, IF NOT EXISTS throughout, DATE
-- columns nullable so an empty string casts to NULL, and the 0050 touch_row
-- trigger plus updated_at index on every table.

CREATE TABLE IF NOT EXISTS shipments (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    reference       TEXT NOT NULL DEFAULT '',
    date            DATE,
    kind            TEXT NOT NULL DEFAULT 'Last-mile',
    customer        TEXT NOT NULL DEFAULT '',
    sales_order     TEXT NOT NULL DEFAULT '',
    delivery_note   TEXT NOT NULL DEFAULT '',
    from_location   TEXT NOT NULL DEFAULT '',
    to_location     TEXT NOT NULL DEFAULT '',
    vehicle         TEXT NOT NULL DEFAULT '',
    driver          TEXT NOT NULL DEFAULT '',
    carrier         TEXT NOT NULL DEFAULT '',
    route           TEXT NOT NULL DEFAULT '',
    packages        TEXT NOT NULL DEFAULT '',
    weight_kg       DOUBLE PRECISION,
    declared_value  DOUBLE PRECISION,
    freight_charge  DOUBLE PRECISION,
    tracking_code   TEXT NOT NULL DEFAULT '',
    eta             DATE,
    delivered_date  DATE,
    status          TEXT NOT NULL DEFAULT 'Draft',
    notes           TEXT NOT NULL DEFAULT '',
    attachments     TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS shipments_reference_uidx ON shipments (reference) WHERE reference <> '';
CREATE UNIQUE INDEX IF NOT EXISTS shipments_tracking_code_uidx ON shipments (tracking_code) WHERE tracking_code <> '';
CREATE INDEX IF NOT EXISTS shipments_status_idx ON shipments (status);
CREATE INDEX IF NOT EXISTS shipments_vehicle_idx ON shipments (lower(vehicle)) WHERE vehicle <> '';

CREATE TABLE IF NOT EXISTS named_routes (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name           TEXT NOT NULL DEFAULT '',
    code           TEXT NOT NULL DEFAULT '',
    zone           TEXT NOT NULL DEFAULT '',
    from_location  TEXT NOT NULL DEFAULT '',
    to_location    TEXT NOT NULL DEFAULT '',
    distance_km    DOUBLE PRECISION,
    est_hours      DOUBLE PRECISION,
    status         TEXT NOT NULL DEFAULT 'Active',
    notes          TEXT NOT NULL DEFAULT ''
);

-- Freight rate card: one row per lane, either direction. A quote is
-- (base + per_tonne × tonnes) × (1 + fuel_surcharge_pct/100), plus
-- border_fee when the lane crosses a border.
CREATE TABLE IF NOT EXISTS lane_rates (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    from_location       TEXT NOT NULL DEFAULT '',
    to_location         TEXT NOT NULL DEFAULT '',
    base_charge         DOUBLE PRECISION NOT NULL DEFAULT 0,
    per_tonne           DOUBLE PRECISION NOT NULL DEFAULT 0,
    fuel_surcharge_pct  DOUBLE PRECISION NOT NULL DEFAULT 0,
    border_fee          DOUBLE PRECISION NOT NULL DEFAULT 0,
    cross_border        BOOLEAN NOT NULL DEFAULT FALSE,
    currency            TEXT NOT NULL DEFAULT 'UGX',
    status              TEXT NOT NULL DEFAULT 'Active',
    notes               TEXT NOT NULL DEFAULT ''
);

-- A note on any desk record. subject_type names the record kind
-- (shipment, vehicle, driver, carrier, customer, lane, route, pod);
-- subject_key is its id, plate or name. author is set by the server.
CREATE TABLE IF NOT EXISTS record_notes (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    subject_type  TEXT NOT NULL DEFAULT '',
    subject_key   TEXT NOT NULL DEFAULT '',
    body          TEXT NOT NULL DEFAULT '',
    author        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS record_notes_subject_idx ON record_notes (subject_type, subject_key);

-- One required paper on one shipment: received, missing, or queried by
-- customs. attachments holds the stored file references, as on shipments.
CREATE TABLE IF NOT EXISTS shipment_documents (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    shipment_ref  TEXT NOT NULL DEFAULT '',
    name          TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL DEFAULT 'missing',
    attachments   TEXT NOT NULL DEFAULT '',
    notes         TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS shipment_documents_one_per_paper
    ON shipment_documents (shipment_ref, lower(name)) WHERE shipment_ref <> '';

ALTER TABLE trip_pods ADD COLUMN IF NOT EXISTS shipment_ref TEXT NOT NULL DEFAULT '';
ALTER TABLE trip_pods ALTER COLUMN trip_id DROP NOT NULL;
CREATE INDEX IF NOT EXISTS trip_pods_shipment_ref_idx ON trip_pods (shipment_ref) WHERE shipment_ref <> '';

-- created_at / updated_at, the touch_row trigger and the updated_at index,
-- exactly as 0050 gives every collection.
DO $$
DECLARE t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['shipments', 'named_routes', 'lane_rates', 'record_notes', 'shipment_documents'] LOOP
        EXECUTE format('ALTER TABLE %I ADD COLUMN IF NOT EXISTS created_at TIMESTAMPTZ NOT NULL DEFAULT now()', t);
        EXECUTE format('ALTER TABLE %I ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ NOT NULL DEFAULT now()', t);
        EXECUTE format('DROP TRIGGER IF EXISTS %I ON %I', t || '_touch', t);
        EXECUTE format('CREATE TRIGGER %I BEFORE INSERT OR UPDATE ON %I FOR EACH ROW EXECUTE FUNCTION touch_row()', t || '_touch', t);
        EXECUTE format('CREATE INDEX IF NOT EXISTS %I ON %I (updated_at DESC)', t || '_updated_at_idx', t);
    END LOOP;
END $$;
