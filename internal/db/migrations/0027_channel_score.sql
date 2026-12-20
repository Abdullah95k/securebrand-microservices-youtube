-- The channel score (the owner, 20 December: "a channel score (reach,
-- relevance, activity) and tiers, so the crawl budget goes to the best
-- channels and dormant ones move down"): 0 to 1, recomputed weekly with the
-- tiers (package discovery, score.go). Kept for every listed core channel,
-- those whose tier was set by hand included (their tier stays).
-- Additions only; nothing others use changes.
ALTER TABLE channels ADD COLUMN score real;
