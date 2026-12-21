-- 0078: base unit changes followed from Finance (units of measure plan, §5).
--
-- finance.stock_item.base_unit_changed carries a change_id. Fleet rescales the
-- linked part (stock, reorder point and quantity, unit cost) in one transaction
-- and records the change here; the primary key makes a replay a no-op. The part's
-- own stock ledger (parts.movements) gets one "adjust" entry of quantity 0 that
-- names the change. Additive and re-runnable. Never edit this file once applied.

CREATE TABLE IF NOT EXISTS part_base_unit_changes (
    change_id    TEXT PRIMARY KEY,
    part_id      UUID NOT NULL REFERENCES parts(id) ON DELETE CASCADE,
    old_uom      TEXT NOT NULL,
    new_uom      TEXT NOT NULL,
    old_per_new  DOUBLE PRECISION NOT NULL,
    qty_factor   DOUBLE PRECISION NOT NULL,
    outcome      TEXT NOT NULL DEFAULT 'applied',
    reason       TEXT NOT NULL DEFAULT '',
    changed_by   TEXT NOT NULL DEFAULT '',
    changed_at   TIMESTAMPTZ,
    applied_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS part_base_unit_changes_part_idx ON part_base_unit_changes (part_id, applied_at DESC);
