-- The official API beside the website (the owner, 26 December). Google counts
-- searches apart (quota_ledger); all other methods share 10,000 units a day,
-- counted here. Additions only; no event carries any of it.
CREATE TABLE api_units (
    day            date PRIMARY KEY,           -- midnight to midnight in US Pacific time
    used           integer NOT NULL DEFAULT 0,
    cap            integer NOT NULL,           -- worker -api-units-per-day
    refused_until  timestamptz,                -- Google refused a call: none before this time
    refused_reason text,
    updated_at     timestamptz NOT NULL DEFAULT now()
);

-- The first look at a waiting channel (discovery's job "look"): only the
-- order of the checks comes from it. Cleared after 30 days.
ALTER TABLE candidates
    ADD COLUMN looked_at  timestamptz,
    ADD COLUMN look_score real;

CREATE INDEX candidates_unlooked ON candidates (hits DESC, first_found) WHERE status = 'new' AND looked_at IS NULL;
