-- The owner's own lists in the ranking of 0043 (26 December): a list
-- imported with "channels import -ranked" isn't listed at once. Its channels
-- wait in the ranking too, with a share of the places of their own
-- (scheduler -follow-owner-share) and no minimum score. Additions only; no
-- event carries these columns, and nothing others use changes.
ALTER TABLE channel_inputs ADD COLUMN ranked boolean NOT NULL DEFAULT false;

-- How the owner's list has the channel: NULL for one that only discovery found.
ALTER TABLE candidates
    ADD COLUMN list_kind     text CHECK (list_kind IN ('core', 'mention')),
    ADD COLUMN list_added_by text,
    ADD COLUMN list_reason   text;

CREATE INDEX candidates_owner_ranking ON candidates (follow_score DESC) WHERE status = 'checked' AND list_kind IS NOT NULL;
