-- What a review over the official API (discovery's job "review"; worker
-- -api-channel-review) makes of a channel that the website's check has
-- decided: only compared, nothing follows from it. The outcome alone is
-- kept, never a title or description, and for 30 days at most. No event
-- carries it. Additions only.
CREATE TABLE api_reviews (
    channel_id      text PRIMARY KEY REFERENCES candidates (channel_id) ON DELETE CASCADE,
    reviewed_at     timestamptz NOT NULL,
    kind            text CHECK (kind IN ('core', 'mention')),  -- NULL: not to be followed
    tier            text,
    decision        text NOT NULL,                             -- why, as in candidates.decision
    channel_score   real,                                      -- the scores as in candidates
    follow_score    real,
    relevance_score real,
    uploads         integer                                    -- uploads it saw, 50 at most; NULL: none could be read
);
CREATE INDEX api_reviews_reviewed ON api_reviews (reviewed_at);
