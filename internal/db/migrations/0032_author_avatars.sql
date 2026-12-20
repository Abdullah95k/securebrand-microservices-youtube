-- Commenters' profile pictures for every commenter (the owner, D-097): each
-- commenter's channel avatar is downloaded once, and again only when it
-- changes, compared by the picture's path without its size options. This
-- table remembers, per commenter, the last picture looked at, found or not,
-- so a missing one isn't asked for again with every comment. Erasing a
-- commenter deletes their row. Additions only; nothing others use changes.
CREATE TABLE author_avatar_checks (
    author_id  text PRIMARY KEY REFERENCES authors (id) ON DELETE CASCADE,
    avatar_key text NOT NULL,                 -- the picture's path, without host or size options
    found      boolean NOT NULL,              -- false: the image host said it doesn't exist
    checked_at timestamptz NOT NULL
);
