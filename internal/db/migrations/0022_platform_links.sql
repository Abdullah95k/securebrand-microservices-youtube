-- Cross-platform hand-offs (the owner, 20 December: "Lets make the
-- discovery more complete by doing all your suggestions"): accounts on the
-- platform's other collectors' platforms (Facebook, Instagram, TikTok) that
-- yts sees on YouTube, in a channel's About links and description or a
-- commenter's. Each goes out once as discovery.candidate.v1 for the
-- collector of its platform. yts's own table; an addition, nothing others
-- use changes.
CREATE TABLE platform_links (
    -- "<platform>:<key>": the platform code and the account's username
    -- (lower case) or native ID.
    ref         text PRIMARY KEY,
    -- The contract's platform code: fb, ig or tt.
    platform    text NOT NULL,
    handle      text,
    native_id   text,
    url         text NOT NULL,
    -- The YouTube channel it was found on (a listed channel or a
    -- commenter), the first time.
    channel_id  text NOT NULL,
    -- about (the About links), description, or profile (a commenter's).
    found_in    text NOT NULL,
    first_seen  timestamptz NOT NULL,
    last_seen   timestamptz NOT NULL
);

CREATE INDEX platform_links_channel ON platform_links (channel_id);
