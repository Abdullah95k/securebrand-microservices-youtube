-- The comment count YouTube showed on a video's page at its last full
-- comment scan (tier A, videos under 3 days old). The next scan compares:
-- an unchanged count means nothing new, if YouTube's count keeps up with
-- its comments (yt_comment_count_checks_total measures that). Kept apart
-- from videos: that table's columns go out in yts's events. Additions only.
CREATE TABLE comment_counts (
    video_id text PRIMARY KEY REFERENCES videos (id) ON DELETE CASCADE,
    count    bigint NOT NULL,
    read_at  timestamptz NOT NULL
);
