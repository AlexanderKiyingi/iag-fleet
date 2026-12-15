-- 0071: readable document numbers for the four Fleet records people quote:
--   trips                     TRP-2026-000001
--   fuel requests             FR-2026-000001
--   vehicle work orders       VWO-2026-000001   (maintenance_items)
--   fuel fills                FL-2026-000001    (fuel_records)
--
-- A driver on the phone, a fuel attendant, a workshop or finance chasing a
-- receipt cannot read out a UUID. 0043 turned the old readable ids into UUIDs,
-- so these records had no number at all. Vehicle work orders take VWO, not WO,
-- so they are never mistaken for the maintenance desk's own work orders.
--
-- The counter is the same design as the warehouse's wh_document_counters: one
-- row per series and year, bumped with an upsert. The bump takes a row lock that
-- is held until the inserting transaction ends, so a number is only consumed if
-- the record that claimed it commits — a rolled-back create leaves no gap.
--
-- Numbers are minted by a BEFORE INSERT trigger rather than in Go. Trips are
-- created by the generic CRUD POST and /bulk, the telemetry trip detector
-- (handlers/iot.go), the fleet-jobs detect-trips job, and the admin import; fuel
-- requests by the generic POST, /bulk, POST /requests/:id/fuel-request and the
-- admin import; fuel fills also by fuel-request fulfilment. A trigger covers
-- every one of them, and any path added later, inside that path's own
-- transaction.
--
-- The number is server-owned in both directions:
--   * INSERT always mints, so a number a client sends is ignored;
--   * UPDATE always keeps the stored number. The generic PUT rewrites every
--     column and the frontend PATCHes `{...item, ...patch}`, so without this a
--     stale or empty echo would overwrite the number.
--
-- Additive only: new table, new nullable columns, partial unique indexes.
-- Re-runnable. Never edit this file once applied; add a new one.

CREATE TABLE IF NOT EXISTS fleet_document_counters (
    scope      TEXT PRIMARY KEY,            -- '<series>:<year>', e.g. 'trip:2026'
    next_value BIGINT NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- fleet_next_document_number claims the next number in a series for the current
-- UTC year: PREFIX-YEAR-000001, restarting at 1 each January. Must be called
-- inside the transaction that writes the record (a trigger always is).
CREATE OR REPLACE FUNCTION fleet_next_document_number(p_series TEXT, p_prefix TEXT)
RETURNS TEXT AS $$
DECLARE
    yr INT := EXTRACT(YEAR FROM (NOW() AT TIME ZONE 'UTC'))::INT;
    n  BIGINT;
BEGIN
    INSERT INTO fleet_document_counters (scope, next_value)
    VALUES (p_series || ':' || yr, 2)
    ON CONFLICT (scope) DO UPDATE SET
        next_value = fleet_document_counters.next_value + 1,
        updated_at = NOW()
    RETURNING next_value - 1 INTO n;
    RETURN p_prefix || '-' || yr || '-' || lpad(n::TEXT, 6, '0');
END;
$$ LANGUAGE plpgsql;

ALTER TABLE trips             ADD COLUMN IF NOT EXISTS trip_no       TEXT;
ALTER TABLE fuel_requests     ADD COLUMN IF NOT EXISTS request_no    TEXT;
ALTER TABLE maintenance_items ADD COLUMN IF NOT EXISTS work_order_no TEXT;
ALTER TABLE fuel_records      ADD COLUMN IF NOT EXISTS fill_no       TEXT;

-- ── Backfill ────────────────────────────────────────────────────────────────
-- Existing rows are numbered in creation order (created_at, then id) within the
-- year they were created, and each counter is set to continue after the
-- highest number backfilled. Re-running is safe: only NULLs are numbered, after
-- any number already issued that year, and the counter only moves forward.
--
-- The 0050 touch triggers are paused for the backfill: giving a row its number
-- is not an edit, and bumping every updated_at would trip the frontend's
-- revision check on records nobody touched. On a re-run the minting triggers
-- below already exist and would mint over the backfill with the current year,
-- so they are dropped first and recreated at the end.

CREATE OR REPLACE FUNCTION fleet_backfill_document_numbers(
    p_table TEXT, p_column TEXT, p_series TEXT, p_prefix TEXT
) RETURNS void AS $$
DECLARE
    pattern TEXT := '^' || p_prefix || '-[0-9]{4}-[0-9]+$';
BEGIN
    EXECUTE format('DROP TRIGGER IF EXISTS %I ON %I', p_table || '_document_number', p_table);
    EXECUTE format('ALTER TABLE %I DISABLE TRIGGER %I', p_table, p_table || '_touch');

    EXECUTE format($q$
        WITH numbered AS (
            SELECT id,
                   EXTRACT(YEAR FROM (created_at AT TIME ZONE 'UTC'))::INT AS yr,
                   ROW_NUMBER() OVER (
                       PARTITION BY EXTRACT(YEAR FROM (created_at AT TIME ZONE 'UTC'))
                       ORDER BY created_at, id
                   ) AS n
              FROM %1$I
             WHERE %2$I IS NULL
        )
        UPDATE %1$I t
           SET %2$I = %3$L || '-' || numbered.yr || '-'
                      || lpad((numbered.n + COALESCE(issued.top, 0))::TEXT, 6, '0')
          FROM numbered
          LEFT JOIN (
                -- Numbers already issued in that year, so a re-run never collides.
                SELECT split_part(%2$I, '-', 2)::INT AS yr,
                       MAX(split_part(%2$I, '-', 3)::BIGINT) AS top
                  FROM %1$I
                 WHERE %2$I ~ %4$L
                 GROUP BY 1
               ) issued ON issued.yr = numbered.yr
         WHERE t.id = numbered.id
    $q$, p_table, p_column, p_prefix, pattern);

    EXECUTE format('ALTER TABLE %I ENABLE TRIGGER %I', p_table, p_table || '_touch');

    -- The counter continues after the backfill: next_value = highest number + 1.
    EXECUTE format($q$
        INSERT INTO fleet_document_counters (scope, next_value)
        SELECT %3$L || ':' || split_part(%2$I, '-', 2),
               MAX(split_part(%2$I, '-', 3)::BIGINT) + 1
          FROM %1$I
         WHERE %2$I ~ %4$L
         GROUP BY split_part(%2$I, '-', 2)
        ON CONFLICT (scope) DO UPDATE SET
            next_value = GREATEST(fleet_document_counters.next_value, EXCLUDED.next_value),
            updated_at = NOW()
    $q$, p_table, p_column, p_series, pattern);

    -- Partial unique: a number is never issued twice; NULL is left out so the
    -- index never blocks an additive deploy.
    EXECUTE format('CREATE UNIQUE INDEX IF NOT EXISTS %I ON %I (%I) WHERE %I IS NOT NULL',
                   p_table || '_' || p_column || '_key', p_table, p_column, p_column);
END;
$$ LANGUAGE plpgsql;

SELECT fleet_backfill_document_numbers('trips',             'trip_no',       'trip',         'TRP');
SELECT fleet_backfill_document_numbers('fuel_requests',     'request_no',    'fuel_request', 'FR');
SELECT fleet_backfill_document_numbers('maintenance_items', 'work_order_no', 'work_order',   'VWO');
SELECT fleet_backfill_document_numbers('fuel_records',      'fill_no',       'fuel_fill',    'FL');

DROP FUNCTION fleet_backfill_document_numbers(TEXT, TEXT, TEXT, TEXT);

-- ── Minting ─────────────────────────────────────────────────────────────────
-- One function per table: plpgsql cannot assign NEW.<column> by name.

CREATE OR REPLACE FUNCTION trips_document_number() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.trip_no IS NOT NULL THEN
        NEW.trip_no := OLD.trip_no;
    ELSE
        -- Every insert, and an update of a row that somehow escaped the backfill.
        NEW.trip_no := fleet_next_document_number('trip', 'TRP');
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION fuel_requests_document_number() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.request_no IS NOT NULL THEN
        NEW.request_no := OLD.request_no;
    ELSE
        NEW.request_no := fleet_next_document_number('fuel_request', 'FR');
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION maintenance_items_document_number() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.work_order_no IS NOT NULL THEN
        NEW.work_order_no := OLD.work_order_no;
    ELSE
        NEW.work_order_no := fleet_next_document_number('work_order', 'VWO');
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION fuel_records_document_number() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.fill_no IS NOT NULL THEN
        NEW.fill_no := OLD.fill_no;
    ELSE
        NEW.fill_no := fleet_next_document_number('fuel_fill', 'FL');
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trips_document_number
    BEFORE INSERT OR UPDATE ON trips
    FOR EACH ROW EXECUTE FUNCTION trips_document_number();

CREATE TRIGGER fuel_requests_document_number
    BEFORE INSERT OR UPDATE ON fuel_requests
    FOR EACH ROW EXECUTE FUNCTION fuel_requests_document_number();

CREATE TRIGGER maintenance_items_document_number
    BEFORE INSERT OR UPDATE ON maintenance_items
    FOR EACH ROW EXECUTE FUNCTION maintenance_items_document_number();

CREATE TRIGGER fuel_records_document_number
    BEFORE INSERT OR UPDATE ON fuel_records
    FOR EACH ROW EXECUTE FUNCTION fuel_records_document_number();
