-- Who sent a request, by the address on their sign-in, so the decision can be
-- emailed to them. created_by cannot serve: a vehicle request keeps the
-- sender's name there, and a fuel request accepts it from the caller, who could
-- then have mail sent to any address.
-- (0084 and 0085 are left for the desk lists and settings the app expects.)
CREATE TABLE IF NOT EXISTS request_senders (
    request_type TEXT NOT NULL,
    request_id   TEXT NOT NULL,
    email        TEXT NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (request_type, request_id)
);
