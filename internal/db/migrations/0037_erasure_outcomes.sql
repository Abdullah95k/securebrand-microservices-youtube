-- What yts answers to each erasure request (lifecycle.erasure_outcomes.v1,
-- contracts v1.15.0; the owner's yes, 22 December): the portal shows our
-- staff that a person's data is gone. Additions only.

-- Something about the account was found by any pass, in a raw file or in
-- the archive: the answer is DONE, else NOTHING_HELD. Never set back, so a
-- replay, which finds nothing left, repeats DONE. NULL (a request finished
-- before this migration): not known, answered DONE.
ALTER TABLE erasure_requests ADD COLUMN held boolean;
-- The newest event_outbox.id when the second pass was done: the answer
-- waits until everything up to it is sent.
ALTER TABLE erasure_requests ADD COLUMN outbox_mark bigint;
-- The answer, and when it was given (put in the outbox). NULL: not yet.
ALTER TABLE erasure_requests ADD COLUMN outcome text
    CHECK (outcome IN ('done', 'nothing_held', 'invalid', 'replacement_taken'));
ALTER TABLE erasure_requests ADD COLUMN outcome_at timestamptz;
