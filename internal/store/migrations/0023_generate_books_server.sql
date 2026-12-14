-- Phase 3d: the server whose job a generate_books mapping records (the job's
-- server id, jobs.Job.ServerID). The held transcripts list (PUT
-- /bridge/transcripts) names only the current server's books, so a Bridge
-- paired again with another server never reports the old one's library ids
-- and paths there, even when the library ids match. Rows from before this
-- migration read '' and are never reported: no mapping kept the server, and
-- the pairing in place may not be the one that ran them. They are still swept
-- and reused as before.
ALTER TABLE generate_books ADD COLUMN server_id TEXT NOT NULL DEFAULT '';
