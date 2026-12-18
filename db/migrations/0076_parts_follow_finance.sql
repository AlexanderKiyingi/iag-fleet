-- 0076: parts follow finance's stock item master.
--
-- Finance owns every stock item. A fleet part is linked to the finance item it
-- stands for by finance_item_id, set by the finance consumer (by id, or once by
-- a unique SKU match); fleet never creates parts from finance events. A linked
-- part takes finance's code (as sku), name and status. Fleet keeps its own
-- category, reorder points, vendor, location and the warehouse stock projection.
--
-- finance_status is finance's status (draft | active | retired), shown beside
-- the part; '' means not linked.
--
-- Additive and re-runnable. Never edit this file once applied; add a new one.

ALTER TABLE parts ADD COLUMN IF NOT EXISTS finance_item_id UUID;
ALTER TABLE parts ADD COLUMN IF NOT EXISTS finance_status TEXT NOT NULL DEFAULT '';

CREATE UNIQUE INDEX IF NOT EXISTS parts_finance_item_id_uidx
    ON parts (finance_item_id)
    WHERE finance_item_id IS NOT NULL;
