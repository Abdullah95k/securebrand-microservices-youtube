-- A video's numbers as the official API gives them, read shortly before the
-- video's comment check (job "counts"; worker -api-comment-counts). Only
-- compared and counted: nothing is skipped and no reading is stored from
-- them. Kept apart from videos: that table's columns go out in yts's events.
-- Rows not read again for 30 days are deleted. Additions only.
CREATE TABLE api_counts (
    video_id text PRIMARY KEY REFERENCES videos (id) ON DELETE CASCADE,
    count    bigint,               -- comments; NULL: the API gave none
    views    bigint,
    likes    bigint,
    read_at  timestamptz NOT NULL,
    base     bigint,               -- count, as it was at the last comment check
    late     text                  -- what that check found although count was the one before: comments, replies
);
CREATE INDEX api_counts_read ON api_counts (read_at);
