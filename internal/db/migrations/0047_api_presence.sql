-- Every held video looked at once a day over the official API (D-168, the
-- owner's wish to notice when a channel removes many videos at once; worker
-- -api-video-looks). Google counts videos.batchGetStats by itself, 10,000
-- units a day, so its units have a table of their own. Additions only; no
-- event carries any of it.
CREATE TABLE api_stats_units (LIKE api_units INCLUDING ALL);

-- The videos about which the API and yts differ. The website decides who was
-- right: the video's own check.
CREATE TABLE api_presence (
    video_id   text PRIMARY KEY REFERENCES videos (id) ON DELETE CASCADE,
    api_has    boolean NOT NULL,       -- false: held as there, the API leaves it out; true: held as gone, the API has it
    since      timestamptz NOT NULL,   -- the look that found it
    asked_at   timestamptz,            -- when the video's own check was brought forward (on); NULL: not yet
    decided_at timestamptz,            -- when that check, or one that came anyway, had decided
    was_right  boolean                 -- the API was
);
CREATE INDEX api_presence_open ON api_presence (since) WHERE decided_at IS NULL;
CREATE INDEX api_presence_asked ON api_presence (asked_at);
