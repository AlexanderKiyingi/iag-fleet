-- 0074: the person who asked for a vehicle can withdraw the request.
--
-- Logistics and Distribution send Fleet vehicle requests (0073). Until Fleet
-- releases the vehicle, the person who sent one may withdraw it; the request
-- stays, marked withdrawn, with who, when and why. Withdrawn requests can't
-- be assigned, approved or released.
--
-- Additive and re-runnable. Never edit this file once applied; add a new one.

ALTER TABLE service_requests ADD COLUMN IF NOT EXISTS withdrawn_at    TIMESTAMPTZ;
ALTER TABLE service_requests ADD COLUMN IF NOT EXISTS withdrawn_by    TEXT NOT NULL DEFAULT '';
ALTER TABLE service_requests ADD COLUMN IF NOT EXISTS withdraw_reason TEXT NOT NULL DEFAULT '';
