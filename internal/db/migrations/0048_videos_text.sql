-- A channel's number of videos with the text it was read from: "1,225
-- videos" is exact, "1.2K videos" (kept as 1200) isn't. Without it the
-- events could only say "at least", and a fall from 1225 to 1200 looked
-- like 25 removed videos (D-168). NULL: read before this.
ALTER TABLE channels ADD COLUMN videos_text text;
ALTER TABLE channel_snapshots ADD COLUMN videos_text text;

-- Comments that one full re-read missed only because their video was gone
-- or had its comments switched off (108 on 29 December), before the release
-- that tells the two apart. None was marked deleted yet. Two real misses in
-- a row mark a comment deleted, so these start again at none.
UPDATE comments m SET missed_sweeps = 0 FROM videos v
    WHERE v.id = m.parent_id AND m.parent_kind = 'video' AND m.deleted_at IS NULL AND m.missed_sweeps > 0
      AND (v.removed_at IS NOT NULL OR v.comments_disabled);
