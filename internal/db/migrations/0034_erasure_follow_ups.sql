-- The owner's D-098 follow-ups (20 December, through the master):
-- 1. Raw files under yts/keep/ that name an account erased under D-098 are
--    rewritten, the same way as the archive: the profile parts go, the
--    posts, videos and comments stay with the replacement for the ID; a
--    file holding nothing but the profile is deleted. raw_files and
--    raw_accounts record which accounts each file names, by keyed hash
--    only, so a later erasure finds its files without reading them all.
-- 2. Each erasure runs a second time about 10 minutes after the first,
--    once every replica's suppression list has refreshed; the account's
--    plain ID is cleared after it.
-- Additions only.

-- When an erasure's first pass ran (NULL: not yet); the second pass is
-- due 10 minutes later.
ALTER TABLE erasure_requests ADD COLUMN first_pass_at timestamptz;

-- The raw files under yts/keep/ the raw scrub has read.
CREATE TABLE raw_files (
    id      bigserial PRIMARY KEY,
    key     text NOT NULL UNIQUE,              -- the file's key in the raw bucket
    read_at timestamptz NOT NULL DEFAULT now() -- when the raw scrub last read it
);

-- The accounts a raw file names: the first 8 bytes of each channel's
-- keyed hash (the suppression list's key for kind 'channel'), never the ID.
CREATE TABLE raw_accounts (
    account bytea  NOT NULL,
    file_id bigint NOT NULL REFERENCES raw_files (id) ON DELETE CASCADE,
    PRIMARY KEY (account, file_id)
);
CREATE INDEX raw_accounts_file ON raw_accounts (file_id);
