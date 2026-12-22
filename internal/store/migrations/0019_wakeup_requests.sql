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
-- When the window waited for was last seen running. One that began later is
-- another window. On rows from before, it was running since it began.
ALTER TABLE session_wakeups ADD COLUMN since_ms INTEGER NOT NULL DEFAULT 0;
UPDATE session_wakeups
   SET since_ms = MAX(armed_ms, due_ms - CASE bucket WHEN 'week' THEN 604800000 ELSE 18000000 END);
-- The highest percentage of that window since the wakeup was noted. The provider
-- sometimes gives usage back within a window, which then has room again.
ALTER TABLE session_wakeups ADD COLUMN peak_pct INTEGER NOT NULL DEFAULT 0;
-- When the windows end that were full already as the session asked, 0 when they
-- were not. The session could work then, so these do not hold its wakeup back.
ALTER TABLE session_wakeups ADD COLUMN full_session_ms INTEGER NOT NULL DEFAULT 0;
ALTER TABLE session_wakeups ADD COLUMN full_week_ms INTEGER NOT NULL DEFAULT 0;
-- When it can go out, as far as is known. The time from then to expire_ms is
-- what is left of its grace, which only runs while it can go out.
ALTER TABLE session_wakeups ADD COLUMN free_ms INTEGER NOT NULL DEFAULT 0;
UPDATE session_wakeups SET free_ms = due_ms;

-- A session can wait for several moments on the clock (bucket 'at'), but still
-- only once for each window of an account. One conversation can be open on two
-- accounts, whose windows reopen at different times.
DROP INDEX IF EXISTS idx_session_wakeups_pending;
CREATE UNIQUE INDEX idx_session_wakeups_pending
  ON session_wakeups (session_uuid, bucket, account_id) WHERE outcome = '' AND bucket <> 'at';
CREATE UNIQUE INDEX idx_session_wakeups_pending_at
  ON session_wakeups (session_uuid, due_ms, account_id) WHERE outcome = '' AND bucket = 'at';
