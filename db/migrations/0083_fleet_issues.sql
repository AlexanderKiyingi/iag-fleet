-- 0083: the issues register — faults reported by drivers, inspections, fault
-- codes and the workshop, before (or instead of) a work order.
--
-- The frontend's Issues page kept these in the browser, and browser storage is
-- wiped at sign-in, so every issue anyone reported was lost on the next
-- reload. This gives them a table.
--
-- issue_no is minted like the 0071 numbers (ISS-2026-000001) and is
-- server-owned: an insert always mints, an update always keeps it.
-- work_order holds the work order's readable number (VWO-…), not its id, so
-- the link reads the same on screen, in exports and on paper.
--
-- Additive and re-runnable. Never edit this file once applied; add a new one.

CREATE TABLE IF NOT EXISTS fleet_issues (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    issue_no     TEXT,
    date         DATE,
    vehicle_id   UUID REFERENCES vehicles(id) ON DELETE SET NULL,
    source       TEXT NOT NULL DEFAULT 'Fleet desk',
    priority     TEXT NOT NULL DEFAULT 'Medium',
    description  TEXT NOT NULL DEFAULT '',
    reported_by  TEXT NOT NULL DEFAULT '',
    status       TEXT NOT NULL DEFAULT 'Open',
    work_order   TEXT NOT NULL DEFAULT '',
    resolution   TEXT NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS fleet_issues_vehicle_idx ON fleet_issues (vehicle_id, date);
CREATE INDEX IF NOT EXISTS fleet_issues_updated_at_idx ON fleet_issues (updated_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS fleet_issues_issue_no_key ON fleet_issues (issue_no) WHERE issue_no IS NOT NULL;

DROP TRIGGER IF EXISTS fleet_issues_touch ON fleet_issues;
CREATE TRIGGER fleet_issues_touch BEFORE INSERT OR UPDATE ON fleet_issues
    FOR EACH ROW EXECUTE FUNCTION touch_row();

CREATE OR REPLACE FUNCTION fleet_issues_document_number() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.issue_no IS NOT NULL THEN
        NEW.issue_no := OLD.issue_no;
    ELSE
        NEW.issue_no := fleet_next_document_number('issue', 'ISS');
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS fleet_issues_document_number ON fleet_issues;
CREATE TRIGGER fleet_issues_document_number
    BEFORE INSERT OR UPDATE ON fleet_issues
    FOR EACH ROW EXECUTE FUNCTION fleet_issues_document_number();
