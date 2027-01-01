-- 0084: the Fleet desk's own lists — budgets, budget requests, purchase orders,
-- stock counts, vehicle contracts and warranties.
--
-- The app kept these in one browser, so nobody else saw them and clearing the
-- browser lost them. One table holds all six: kind says which list, data holds
-- the form's fields as they were typed. The app moves each browser's rows here
-- the first time it finds the table, under the ids they already have.
--
-- Numbered 0084 because 0086 left the place for it; the runner applies any
-- file it has not recorded, so landing after 0088 is safe.
--
-- Additive and re-runnable. Never edit this file once applied; add a new one.

CREATE TABLE IF NOT EXISTS desk_records (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    kind        TEXT NOT NULL CHECK (kind IN
        ('budget', 'budget-request', 'purchase-order', 'stock-count', 'contract', 'warranty')),
    data        JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(data) = 'object'),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS desk_records_kind_idx ON desk_records (kind, updated_at DESC);

DROP TRIGGER IF EXISTS desk_records_touch ON desk_records;
CREATE TRIGGER desk_records_touch BEFORE INSERT OR UPDATE ON desk_records
    FOR EACH ROW EXECUTE FUNCTION touch_row();
