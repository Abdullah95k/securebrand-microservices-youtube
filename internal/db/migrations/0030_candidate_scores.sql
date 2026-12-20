-- Analysis's score of yts's discovery candidates (analysis.candidate_score.v1,
-- contracts v1.3.0 to v1.5.0): collectors order their candidate checks by
-- it and drop nothing. Kept apart from candidates, so a score never changes
-- the candidate event yts sends (that would have analysis score it again).
-- Additions only; nothing others use changes.
CREATE TABLE candidate_scores (
    channel_id         text PRIMARY KEY,
    score              real,
    band               text,                          -- high, medium, low or NULL
    topics             text[] NOT NULL DEFAULT '{}',  -- the topics the channel is closest to, closest first
    matched_keywords   text[] NOT NULL DEFAULT '{}',  -- contracts.KeywordID
    event_id           text,
    candidate_event_id text,                          -- the discovery.candidate.v1 event scored
    scored_at          timestamptz NOT NULL,
    received_at        timestamptz NOT NULL DEFAULT now()
);

-- A candidate check's place in its priority: analysis's band (or, without
-- one, its score) puts high ones first and low ones last, as tiers A and B
-- and the Iraq filter's low ones do (queue_rank); the rest keep their turn.
CREATE FUNCTION score_rank(band text, score real) RETURNS smallint LANGUAGE sql IMMUTABLE AS $$
    SELECT (CASE WHEN band = 'high' OR COALESCE(band, '') = '' AND score >= 0.7 THEN 1
                 WHEN band = 'low' OR COALESCE(band, '') = '' AND score < 0.3 THEN 3
                 ELSE 2 END)::smallint
$$;

-- New jobs: a candidate check takes its channel's score rank when analysis
-- scored it; everything else as before.
CREATE OR REPLACE FUNCTION schedule_tier_rank() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.tier_rank := COALESCE(
        CASE WHEN NEW.kind = 'candidate' THEN
            (SELECT score_rank(band, score) FROM candidate_scores WHERE channel_id = NEW.channel_id) END,
        (SELECT queue_rank(tier, relevance_score) FROM channels WHERE id = NEW.channel_id),
        2);
    RETURN NEW;
END $$;

-- A channel's tier or relevance changing moves its jobs, except a scored
-- candidate check, which keeps analysis's order.
CREATE OR REPLACE FUNCTION channels_tier_rank() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE schedule SET tier_rank = queue_rank(NEW.tier, NEW.relevance_score)
        WHERE channel_id = NEW.id AND tier_rank <> queue_rank(NEW.tier, NEW.relevance_score)
          AND NOT (kind = 'candidate' AND EXISTS (SELECT 1 FROM candidate_scores WHERE channel_id = NEW.id));
    RETURN NULL;
END $$;
