-- Who is emailed about requests, kept in Fleet Settings. A list with nobody on
-- it falls back to the desk's list in iag-notifications.
CREATE TABLE IF NOT EXISTS request_email_lists (
    list       TEXT PRIMARY KEY CHECK (list IN ('vehicle', 'fuel', 'procurement')),
    emails     TEXT[] NOT NULL DEFAULT '{}',
    updated_by TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
