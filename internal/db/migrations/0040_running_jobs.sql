-- The jobs that run now, by channel (a few dozen rows of a large table):
-- before a job starts, the worker counts its channel's running jobs
-- (-channel-jobs; the owner, 25 December). Without this index that reads
-- the whole queue each time. An addition only.
CREATE INDEX schedule_running ON schedule (channel_id) WHERE lease_until IS NOT NULL;
