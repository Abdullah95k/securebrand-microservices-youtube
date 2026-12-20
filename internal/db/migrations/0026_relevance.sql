-- The Iraq filter (the owner, 20 December: discovery made more complete):
-- what a candidate check found ties a channel to Iraq, and how strongly.
-- Additions only; nothing others use changes.
ALTER TABLE candidates
    ADD COLUMN relevance_score real,
    ADD COLUMN relevance_rules text[],
    -- The contract's keyword IDs of the Iraq keywords its texts matched.
    ADD COLUMN relevance_keywords text[];

-- The same score on a listed channel discovery admitted (NULL for the
-- owner's own); low ones are crawled last.
ALTER TABLE channels ADD COLUMN relevance_score real;

-- Crawled last: within a priority, a channel discovery admitted with a low
-- Iraq score (under 0.3) goes after everyone else, whatever its tier (rank
-- 3; A is 0, B is 1, the rest 2, as D-052 set them).
CREATE FUNCTION queue_rank(tier text, relevance real) RETURNS smallint LANGUAGE sql IMMUTABLE AS $$
    SELECT (CASE WHEN relevance IS NOT NULL AND relevance < 0.3 THEN 3
                 WHEN tier = 'A' THEN 0 WHEN tier = 'B' THEN 1 ELSE 2 END)::smallint
$$;

CREATE OR REPLACE FUNCTION schedule_tier_rank() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.tier_rank := COALESCE((SELECT queue_rank(tier, relevance_score) FROM channels WHERE id = NEW.channel_id), 2);
    RETURN NEW;
END $$;

CREATE OR REPLACE FUNCTION channels_tier_rank() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE schedule SET tier_rank = queue_rank(NEW.tier, NEW.relevance_score)
        WHERE channel_id = NEW.id AND tier_rank <> queue_rank(NEW.tier, NEW.relevance_score);
    RETURN NULL;
END $$;
DROP TRIGGER channels_tier_rank ON channels;
CREATE TRIGGER channels_tier_rank AFTER INSERT OR UPDATE OF tier, relevance_score ON channels
    FOR EACH ROW EXECUTE FUNCTION channels_tier_rank();
