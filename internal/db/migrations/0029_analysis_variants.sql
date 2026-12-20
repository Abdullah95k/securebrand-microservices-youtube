-- Analysis's keyword variants (analysis.keyword_variants.v1, contracts
-- v1.3.0 to v1.5.0): Iraqi dialect spellings, Arabizi, nicknames,
-- misspellings, Kurdish and hashtags of each keyword on the shared list. The
-- relay reads the compacted topic; each message replaces the variants of one
-- source keyword, and a tombstone drops them. Kept apart from
-- keyword_variants so a replacement or a tombstone touches analysis's
-- spellings only. Additions only; nothing others use changes.

-- One row per source keyword: the newest version applied.
CREATE TABLE analysis_variant_sets (
    keyword_id   text PRIMARY KEY,            -- KeywordVariants.keyword_id, the topic's key
    yts_keyword  bigint NOT NULL REFERENCES keywords (id) ON DELETE CASCADE,
    version      bigint NOT NULL,
    input_hash   text,
    event_id     text,
    generated_at timestamptz,
    variants     integer NOT NULL,
    received_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE analysis_variants (
    from_keyword_id text NOT NULL REFERENCES analysis_variant_sets (keyword_id) ON DELETE CASCADE,
    keyword_id      bigint NOT NULL REFERENCES keywords (id) ON DELETE CASCADE,
    variant         text NOT NULL,           -- as analysis spells it
    normalized      text NOT NULL,
    lang            text,                    -- ar, ar-Latn, ckb, kmr, en
    kind            text NOT NULL,           -- keyword (the source spelling), dialect, arabizi, nickname, misspelling, kurdish, hashtag, other
    script          text,
    confidence      real,
    -- Also a common word or another name: it counts only beside another
    -- keyword, and is never searched on its own.
    ambiguous       boolean NOT NULL DEFAULT false,
    PRIMARY KEY (from_keyword_id, normalized)
);
CREATE INDEX analysis_variants_keyword ON analysis_variants (keyword_id);
