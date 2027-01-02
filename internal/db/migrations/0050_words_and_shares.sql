-- Words that only say "general" and channels from abroad (2 January). No
-- event carries these, and nothing others use changes. Additions only.

-- When a word was found to be as usual at channels from abroad as at Iraqi
-- ones (internal/suggest): it then counts only beside another keyword. Once:
-- a word set back by hand ("keywords set -ambiguous=false", or pinned by
-- analysis) isn't judged again.
ALTER TABLE keywords ADD COLUMN general_at timestamptz;
ALTER TABLE discovered_keywords ADD COLUMN general_at timestamptz;

-- How much of a channel from abroad is about Iraq, measured daily over 28
-- days (internal/discovery, share.go; the owner's 10%, D-076), for the
-- channels discovery found by itself.
CREATE TABLE channel_shares (
    channel_id  text PRIMARY KEY REFERENCES channels (id) ON DELETE CASCADE,
    measured_at timestamptz NOT NULL,
    uploads     integer NOT NULL,     -- uploads of the last 28 days
    matching    integer NOT NULL,     -- of them, about Iraq
    other_words integer NOT NULL,     -- of them, also without yts's own suggested words
    low_since   timestamptz,          -- collected in full and under 10% since; NULL: it isn't
    back_at     timestamptz,          -- when it last went back to "only what matches"
    up_at       timestamptz           -- when its share last moved it up to full collection
);
