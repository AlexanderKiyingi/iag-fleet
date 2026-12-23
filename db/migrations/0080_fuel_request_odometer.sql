-- 0080: a fuel request records the vehicle's odometer when it is raised.
--
-- Stored in km like every other reading (fuel_records.odo, inspections.odo);
-- the request may be typed in miles and is converted on write. 0 means not
-- recorded: requests raised before this column have none. New requests must
-- carry one (checked by the service, not here, so old rows stay valid).
--
-- Additive and re-runnable. Never edit this file once applied; add a new one.

ALTER TABLE fuel_requests ADD COLUMN IF NOT EXISTS odo DOUBLE PRECISION NOT NULL DEFAULT 0;
