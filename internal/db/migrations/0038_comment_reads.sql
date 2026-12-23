-- When each video's comments were last read, how many are held, and the
-- count YouTube showed then: the contract's ItemCoverage (synced_at,
-- comments_collected, comments_reported), sent after each reading (the
-- owner's yes, 23 December). The state and the completeness stay in
-- videos. Kept apart from videos: that table's columns go out in yt.video.v1.
-- No row: the comments were never read, or only before this migration (the
-- scheduler's "comment coverage catch-up" adds those). Additions only.
CREATE TABLE comment_reads (
    video_id  text PRIMARY KEY REFERENCES videos (id) ON DELETE CASCADE,
    -- When the last reading ended. For a video read only before this
    -- migration: when the last of its comments was seen; NULL if it had none.
    read_at   timestamptz,
    collected bigint NOT NULL,  -- comments and replies held, deleted ones left out
    reported  bigint            -- NULL: YouTube showed no count
);
