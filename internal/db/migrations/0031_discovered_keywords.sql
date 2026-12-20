-- Analysis's discovered keywords (analysis.discovered_keywords.v1,
-- contracts v1.7.0; the owner, D-094 and REQ-027): extra search terms
-- analysis finds next to the tracked brands, accepted by a model, at most
-- 20 per group. The relay reads the compacted topic; each message replaces
-- one term, and a tombstone means stop searching it. A term joins its
-- group's keyword like analysis's variants do, at lower trust than the
-- owner's list:
--   - a spelling the list (or a variant) already has stays the list's;
--   - its searches wait behind the list's, best score first, on the website
--     only and at the base rate (never the official API);
--   - it stops at expires_at unless pinned.
-- Additions only; nothing others use changes.

CREATE TABLE discovered_keywords (
    keyword_id      text PRIMARY KEY,             -- DiscoveredKeyword.keyword_id, the topic's key
    yts_keyword     bigint NOT NULL REFERENCES keywords (id) ON DELETE CASCADE,  -- the group's keyword
    grp             text NOT NULL,
    spelling        text NOT NULL,
    normalized      text NOT NULL,
    lang            text NOT NULL,                -- ar, ar-Latn, ckb, kmr, en
    script          text,                         -- arabic, latin
    entity_id       text,                         -- the tracked or approved entity it is tied to
    source          text NOT NULL,                -- hashtag, phrase, rising, entity, pinned, other
    score           real,                         -- 0 to 1
    -- Also a common word or another name: it counts only beside another
    -- keyword, and is never searched on its own.
    ambiguous       boolean NOT NULL DEFAULT false,
    pinned          boolean NOT NULL DEFAULT false, -- set by a person: no expiry
    first_seen_at   timestamptz,
    last_matched_at timestamptz,
    expires_at      timestamptz,
    evidence_items   integer,                     -- over the last 7 days of matched items
    evidence_authors integer,
    evidence_sources integer,
    evidence_trend   real,
    version         bigint NOT NULL,
    event_id        text,
    decided_at      timestamptz,
    received_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX discovered_keywords_keyword ON discovered_keywords (yts_keyword);
CREATE INDEX discovered_keywords_normalized ON discovered_keywords (normalized);
-- A discovered term gives way to a variant with the same spelling.
CREATE INDEX analysis_variants_normalized ON analysis_variants (normalized);

-- A search term from analysis's discovered keywords: searched after the
-- list's, at the base rate and on the website only.
ALTER TABLE search_terms ADD COLUMN discovered boolean NOT NULL DEFAULT false;
