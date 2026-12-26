-- One ranking of every channel discovery accepted, not one per day (the
-- owner, 26 December). With worker -rank-candidates a candidate check no
-- longer lists the channel it accepts: the candidate waits with status
-- "checked", and the scheduler follows the best of the whole list
-- (discovery.Follow). Additions only; no event carries these columns, and
-- nothing others use changes.
ALTER TABLE candidates
    ADD COLUMN title         text,        -- as the check read it on the channel's page
    ADD COLUMN subscribers   bigint,
    ADD COLUMN channel_score real,        -- discovery.ScoreChannel's total
    ADD COLUMN follow_score  real,        -- its place in the ranking: channel_score times relevance to Iraq
    ADD COLUMN follow_kind   text CHECK (follow_kind IN ('core', 'mention')),
    ADD COLUMN follow_tier   text,        -- the tier it starts in
    ADD COLUMN followed_at   timestamptz; -- when the ranking listed it

CREATE INDEX candidates_ranking ON candidates (follow_score DESC) WHERE status = 'checked';
