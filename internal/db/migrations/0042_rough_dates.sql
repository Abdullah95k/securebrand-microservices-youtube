-- Videos that a search, a hashtag page or the trending page found before
-- the fix of 26 December, and that never got an exact date, still carry a
-- date from "3 weeks ago" or "1 year ago" that is marked precise to the day
-- (899 on that day). They get the precision their text had, so that the
-- next reading puts the date on the video's page, or the player's, in its
-- place. A date from the official API gets the precision new ones have (2
-- days): less precise than any on the website. No date changes here, and
-- nothing is deleted.
--
-- Their next reading, a week or a month away, comes forward: spread over
-- half a day, and from an hour on, because the release before this one still
-- runs while the migrations do and would keep the old date.
WITH rough AS (
    UPDATE videos SET published_precision_s = CASE
            WHEN source = 'api_search' THEN 2 * 86400
            WHEN first_seen - published_at < interval '30 days' THEN 7 * 86400
            WHEN first_seen - published_at < interval '365 days' THEN 30 * 86400
            ELSE 365 * 86400 END
        WHERE published_precision_s = 86400 AND (source = 'api_search' OR
            source IN ('web_search', 'hashtag_search', 'trending') AND first_seen - published_at >= interval '7 days')
        RETURNING id)
UPDATE schedule s SET due_at = LEAST(s.due_at, now() + interval '1 hour' + random() * interval '12 hours')
    FROM rough r
    WHERE s.kind = 'video' AND s.entity_id = r.id AND s.due_at > now() + interval '1 hour' AND s.dead_at IS NULL
      AND (s.lease_until IS NULL OR s.lease_until < now());
