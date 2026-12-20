-- Candidates from the platform's other collectors (the owner, 20 December:
-- discovery made more complete): YouTube channels that fbs, igs or tks found
-- (a link in an Instagram bio, say) arrive as discovery.candidate.v1 aimed
-- at YouTube and go through yts's usual candidate check. Additions only;
-- nothing others use changes.

-- Who handed a candidate in, from which platform and how they found it, so
-- the outcome event can say so (the first hand-off is kept).
ALTER TABLE candidates
    ADD COLUMN handoff_by text,
    ADD COLUMN handoff_from text,
    ADD COLUMN handoff_source text;

-- A handle or address handed in without a channel ID, until it is resolved.
CREATE TABLE candidate_inputs (
    input         text PRIMARY KEY,   -- "@name" or a youtube.com address
    found_by      text NOT NULL,      -- the collector: fbs, igs, tks
    from_platform text,               -- its platform code: fb, ig, tt
    source        text,               -- the contract's Source name
    first_seen    timestamptz NOT NULL,
    resolved_at   timestamptz,
    channel_id    text,               -- once resolved
    error         text                -- why it could not be resolved
);

CREATE INDEX candidate_inputs_channel ON candidate_inputs (channel_id);
