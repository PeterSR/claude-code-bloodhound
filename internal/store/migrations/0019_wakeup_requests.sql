-- Wakeups a session asked for itself.
--
-- Until now a row here was always bloodhound's own promise, made when a project
-- asked for it and a warning went out. A session can now ask for one, with or
-- without a promise for the same window beside it. Both are the same wakeup, so
-- they share the row: asked_ms says that the session asked, and reason still
-- says what bloodhound warned about.

-- Whose window it is. 0 on the rows from before, whose account is looked up by
-- session as it always was.
ALTER TABLE session_wakeups ADD COLUMN account_id INTEGER NOT NULL DEFAULT 0;
-- When the session last asked, 0 when it never did.
ALTER TABLE session_wakeups ADD COLUMN asked_ms INTEGER NOT NULL DEFAULT 0;
-- What the session wants to read when it is woken, in its own words.
ALTER TABLE session_wakeups ADD COLUMN ask_note TEXT NOT NULL DEFAULT '';
-- The newest event when a request was noted. A window.reset after it is the one
-- waited for, also when its reading was taken just before the request.
ALTER TABLE session_wakeups ADD COLUMN after_event_id INTEGER NOT NULL DEFAULT 0;

-- A session can wait for several moments on the clock (bucket 'at'), but still
-- only once for each window of an account. One conversation can be open on two
-- accounts, whose windows reopen at different times.
DROP INDEX IF EXISTS idx_session_wakeups_pending;
CREATE UNIQUE INDEX idx_session_wakeups_pending
  ON session_wakeups (session_uuid, bucket, account_id) WHERE outcome = '' AND bucket <> 'at';
CREATE UNIQUE INDEX idx_session_wakeups_pending_at
  ON session_wakeups (session_uuid, due_ms, account_id) WHERE outcome = '' AND bucket = 'at';
