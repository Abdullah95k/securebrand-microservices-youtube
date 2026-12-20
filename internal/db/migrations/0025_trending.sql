-- Trending in Iraq (the owner, 20 December: discovery made more complete,
-- all of it on): the website's trending page for region IQ is a fourth
-- search engine. The official API's most-popular chart is stored as 'api'
-- hits, so its 30-day rule applies. An addition; nothing others use changes.
ALTER TABLE search_hits DROP CONSTRAINT search_hits_engine_check;
ALTER TABLE search_hits ADD CONSTRAINT search_hits_engine_check CHECK (engine IN ('api', 'web', 'hashtag', 'trending'));
