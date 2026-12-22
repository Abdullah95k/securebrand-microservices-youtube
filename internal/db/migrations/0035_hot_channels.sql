-- Channels the platform's account registry asked to keep hot
-- (registry.account_request.v1; D-088: clients' accounts "checked hourly").
-- A hot channel is a core channel in tier A until the registry releases it;
-- kind and tier here are what it goes back to. Kept apart from channels:
-- which accounts clients watch is confidential, and channels' columns go
-- out in yts's events. Additions only.
CREATE TABLE hot_channels (
    channel_id text PRIMARY KEY REFERENCES channels (id) ON DELETE CASCADE,
    kind       text NOT NULL CHECK (kind IN ('core', 'mention')),
    tier       text NOT NULL CHECK (tier IN ('A', 'B', 'C', 'D', 'M')),
    since      timestamptz NOT NULL DEFAULT now()
);
