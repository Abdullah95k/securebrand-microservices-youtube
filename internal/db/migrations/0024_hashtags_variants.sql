-- Search made more complete (the owner, 20 December: "Lets make the
-- discovery more complete by doing all your suggestions"). Additions only.

-- Hashtag pages (youtube.com/hashtag/<word>) are a third search engine
-- beside the website's search and the official API.
ALTER TABLE search_hits DROP CONSTRAINT search_hits_engine_check;
ALTER TABLE search_hits ADD CONSTRAINT search_hits_engine_check CHECK (engine IN ('api', 'web', 'hashtag'));

-- Where a spelling came from: NULL for the seed list and the admin's own,
-- 'list' for the expanded variants imported from a plain list (Iraqi
-- dialect spellings, Arabizi, nicknames, Kurdish, hashtags; analysis will
-- produce them). Replacing a keyword's spellings keeps the listed ones.
ALTER TABLE keyword_variants ADD COLUMN source text;
