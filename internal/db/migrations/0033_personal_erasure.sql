-- The owner's D-098 (20 December): "Yes but not delete the posts and their
-- data just delete the personal information". Erasure requests come from the
-- client service on lifecycle.erasure.v1 (contracts v1.8.0). An erased
-- account's profile goes; its videos, posts, comments and media stay under
-- the replacement ID the request names. Additions only (two CHECKs widened).

-- The replacement of an erased account ("erased:<random>", the native part
-- of "yt:account:erased:<random>"): content the account publishes later is
-- stored under it. NULL for the older entries, whose data is dropped.
ALTER TABLE suppression_list ADD COLUMN replacement text;

-- A request from lifecycle.erasure.v1 (source 'contract'), kind 'account'.
-- 'recorded': read while the mode is "record" (counted, nothing changed);
-- it is carried out once the mode is "apply".
ALTER TABLE erasure_requests DROP CONSTRAINT erasure_requests_kind_check;
ALTER TABLE erasure_requests ADD CONSTRAINT erasure_requests_kind_check
    CHECK (kind IN ('author', 'channel', 'video', 'comment', 'post', 'account'));
ALTER TABLE erasure_requests DROP CONSTRAINT erasure_requests_status_check;
ALTER TABLE erasure_requests ADD CONSTRAINT erasure_requests_status_check
    CHECK (status IN ('pending', 'done', 'failed', 'recorded'));
ALTER TABLE erasure_requests ADD COLUMN source       text NOT NULL DEFAULT 'admin'; -- admin or contract
ALTER TABLE erasure_requests ADD COLUMN replacement  text;        -- "erased:<random>"
ALTER TABLE erasure_requests ADD COLUMN request_ref  text;        -- the record's request_id
ALTER TABLE erasure_requests ADD COLUMN event_id     text;        -- the record's event_id
ALTER TABLE erasure_requests ADD COLUMN order_ref    text;        -- "D-098/<request reference>"
ALTER TABLE erasure_requests ADD COLUMN requested_at timestamptz; -- when the client service accepted it
-- One request per account from the contract: a record read again (a replay)
-- updates it.
CREATE UNIQUE INDEX erasure_requests_contract ON erasure_requests (target_key) WHERE source = 'contract';
