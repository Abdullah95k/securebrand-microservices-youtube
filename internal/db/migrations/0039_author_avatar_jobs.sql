-- Commenters' waiting profile pictures, oldest due first: the worker keeps
-- some of its jobs for them (-avatar-workers; the owner, 25 December). They
-- are the last in the queue's order, so without this index finding them
-- means reading past every other due job. An addition only.
CREATE INDEX schedule_author_avatars ON schedule (due_at)
    WHERE kind = 'media' AND starts_with(entity_id, 'author_avatar:') AND dead_at IS NULL;
