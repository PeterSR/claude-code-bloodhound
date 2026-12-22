package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// BucketTime is the bucket of a wakeup that waits for a moment on the clock
// rather than for a limit window.
const BucketTime = "at"

// MaxTimedWakeups bounds how many moments one session can wait for at a time.
// Windows need no bound: there is one wakeup for each.
const MaxTimedWakeups = 10

// RequestGrace is how long after its moment a wakeup the session asked for is
// still worth delivering. It is longer than a promise's, because the session is
// waiting for it: a laptop that was closed for the night still delivers it.
const RequestGrace = 24 * time.Hour

// ErrTooManyWakeups is returned when a session waits for MaxTimedWakeups
// moments already.
var ErrTooManyWakeups = errors.New("too many wakeups are waiting for this session")

// Outcomes a promise can end in. The empty string is the fourth state and the
// only one that is not an ending: still pending.
const (
	// WakeupDelivered: the session was written to when the window reopened.
	WakeupDelivered = "delivered"
	// WakeupExpired: the deadline came and went far enough that writing would
	// be an interruption rather than a resumption, or nobody was listening for
	// long enough that there is plainly nothing there any more.
	WakeupExpired = "expired"
	// WakeupSuperseded: the window reopened but another window this session
	// was warned about is still shut, so waking it would hand it back the same
	// wall it stopped at. The later promise carries it instead.
	WakeupSuperseded = "superseded"
)

// SessionWakeup is one promise: this session, this window, this deadline.
type SessionWakeup struct {
	ID          int64
	SessionUUID string
	PID         int
	Cwd         string
	Bucket      string
	// Reason is the pressure line that caused the stop, so the message on the
	// far side can say what it is resuming from.
	Reason     string
	ArmedMS    int64
	DueMS      int64
	ExpireMS   int64
	Attempts   int
	Outcome    string
	ResolvedMS int64
	Note       string

	// AccountID is whose window it is, 0 when that was not recorded.
	AccountID int64
	// AskedMS is when the session asked for this itself, 0 when it did not.
	AskedMS int64
	// AskNote is what the session wants to read then, in its own words.
	AskNote string
	// AfterEventID is the newest event when the request was noted.
	AfterEventID int64
}

// Asked reports whether the session asked for this wakeup itself.
func (w SessionWakeup) Asked() bool { return w.AskedMS > 0 }

// Promised reports whether bloodhound promised this wakeup under pressure,
// which it can have done for one the session asked for as well.
func (w SessionWakeup) Promised() bool { return !w.Asked() || w.Reason != "" }

// Armed returns the moment the promise was made.
func (w SessionWakeup) Armed() time.Time { return time.UnixMilli(w.ArmedMS) }

// Due returns the moment the window reopens.
func (w SessionWakeup) Due() time.Time { return time.UnixMilli(w.DueMS) }

// ArmWakeup records that a session was told to stop and will be written to
// when its window reopens.
//
// A pending promise for the same session and window is refreshed rather than
// duplicated. Pressure that crosses twice inside one window is one stop with
// one far side, and the newer reading has the better deadline: a window whose
// reset moved (a poll landing between two warnings can revise it) should wake
// the session at the moment it actually reopens, not the moment the first
// warning guessed.
//
// A request of the session for the same window is that same wakeup too: it takes
// the reason and the fresher deadline, and keeps its note and its longer grace.
// Unless the promise is about another account's window, which can happen just
// after a session was moved. What the session asked for then stays as it is.
func (s *Store) ArmWakeup(ctx context.Context, w SessionWakeup) (int64, error) {
	res, err := s.DB.ExecContext(ctx, `
		INSERT INTO session_wakeups
		    (session_uuid, pid, cwd, bucket, reason, armed_ms, due_ms, expire_ms, account_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (session_uuid, bucket) WHERE outcome = '' AND bucket <> 'at'
		DO UPDATE SET
		    pid        = excluded.pid,
		    cwd        = excluded.cwd,
		    reason     = excluded.reason,
		    due_ms     = excluded.due_ms,
		    expire_ms  = CASE WHEN asked_ms > 0 THEN excluded.due_ms + (expire_ms - due_ms)
		                      ELSE excluded.expire_ms END,
		    account_id = excluded.account_id
		WHERE asked_ms = 0 OR account_id = excluded.account_id`,
		w.SessionUUID, w.PID, w.Cwd, w.Bucket, w.Reason, w.ArmedMS, w.DueMS, w.ExpireMS, w.AccountID)
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	return id, nil
}

// RequestWakeup records that a session asked to be woken, and returns the
// wakeup as it now stands. Asking again for the same window, or the same
// moment, refreshes the one that is waiting. Its note stays when the new
// request has none.
func (s *Store) RequestWakeup(ctx context.Context, w SessionWakeup) (SessionWakeup, error) {
	target := `(session_uuid, bucket) WHERE outcome = '' AND bucket <> 'at'`
	if w.Bucket == BucketTime {
		target = `(session_uuid, due_ms) WHERE outcome = '' AND bucket = 'at'`
		var others int
		if err := s.DB.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM session_wakeups
			 WHERE outcome = '' AND bucket = 'at' AND session_uuid = ? AND due_ms <> ?`,
			w.SessionUUID, w.DueMS).Scan(&others); err != nil {
			return SessionWakeup{}, err
		}
		if others >= MaxTimedWakeups {
			return SessionWakeup{}, ErrTooManyWakeups
		}
	}
	rows, err := s.queryWakeups(ctx, `
		INSERT INTO session_wakeups
		    (session_uuid, pid, cwd, bucket, armed_ms, due_ms, expire_ms,
		     account_id, asked_ms, ask_note, after_event_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT `+target+`
		DO UPDATE SET
		    pid            = excluded.pid,
		    cwd            = excluded.cwd,
		    reason         = CASE WHEN account_id IN (0, excluded.account_id) THEN reason ELSE '' END,
		    due_ms         = excluded.due_ms,
		    expire_ms      = excluded.expire_ms,
		    account_id     = excluded.account_id,
		    asked_ms       = excluded.asked_ms,
		    ask_note       = CASE WHEN excluded.ask_note <> '' THEN excluded.ask_note ELSE ask_note END,
		    after_event_id = excluded.after_event_id
		RETURNING `+wakeupColumns,
		w.SessionUUID, w.PID, w.Cwd, w.Bucket, w.AskedMS, w.DueMS, w.ExpireMS,
		w.AccountID, w.AskedMS, w.AskNote, w.AfterEventID)
	if err != nil {
		return SessionWakeup{}, err
	}
	if len(rows) != 1 {
		return SessionWakeup{}, sql.ErrNoRows
	}
	return rows[0], nil
}

const wakeupColumns = `id, session_uuid, pid, cwd, bucket, reason,
	armed_ms, due_ms, expire_ms, attempts, outcome, COALESCE(resolved_ms, 0), note,
	account_id, asked_ms, ask_note, after_event_id`

// queryWakeups runs a statement that yields wakeupColumns.
func (s *Store) queryWakeups(ctx context.Context, query string, args ...any) ([]SessionWakeup, error) {
	rows, err := s.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionWakeup
	for rows.Next() {
		var w SessionWakeup
		if err := rows.Scan(&w.ID, &w.SessionUUID, &w.PID, &w.Cwd, &w.Bucket, &w.Reason,
			&w.ArmedMS, &w.DueMS, &w.ExpireMS, &w.Attempts, &w.Outcome, &w.ResolvedMS, &w.Note,
			&w.AccountID, &w.AskedMS, &w.AskNote, &w.AfterEventID); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// PendingWakeups returns every promise not yet resolved, oldest deadline
// first.
//
// The whole pending set rather than only what is due, because deciding
// whether a due promise should fire needs to see the others: a session warned
// about both windows must not be woken by the first one reopening while the
// second is still shut. The set is bounded by how many sessions are running,
// so reading all of it costs nothing.
func (s *Store) PendingWakeups(ctx context.Context) ([]SessionWakeup, error) {
	return s.queryWakeups(ctx, `SELECT `+wakeupColumns+` FROM session_wakeups
		 WHERE outcome = '' ORDER BY due_ms ASC, id ASC`)
}

// PendingWakeupsFor is PendingWakeups for one session.
func (s *Store) PendingWakeupsFor(ctx context.Context, sessionUUID string) ([]SessionWakeup, error) {
	return s.queryWakeups(ctx, `SELECT `+wakeupColumns+` FROM session_wakeups
		 WHERE outcome = '' AND session_uuid = ? ORDER BY due_ms ASC, id ASC`, sessionUUID)
}

// RecentWakeups returns promises in reverse order of when they were made,
// pending ones included. What `bloodhound wakeups` prints.
func (s *Store) RecentWakeups(ctx context.Context, limit int) ([]SessionWakeup, error) {
	if limit <= 0 {
		limit = 20
	}
	return s.queryWakeups(ctx, `SELECT `+wakeupColumns+` FROM session_wakeups
		 ORDER BY armed_ms DESC, id DESC LIMIT ?`, limit)
}

// CancelWakeupFor drops one pending wakeup of a session, and reports whether
// there was one. The id of another session's wakeup does nothing.
func (s *Store) CancelWakeupFor(ctx context.Context, sessionUUID string, id, nowMS int64) (bool, error) {
	res, err := s.DB.ExecContext(ctx, `
		UPDATE session_wakeups
		   SET outcome = ?, resolved_ms = ?, note = 'cancelled by the session'
		 WHERE outcome = '' AND id = ? AND session_uuid = ?`,
		WakeupExpired, nowMS, id, sessionUUID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// HoldWakeup keeps a wakeup that is due waiting until untilMS, with the grace
// it had counted from there, so that it does not go stale in the meantime.
func (s *Store) HoldWakeup(ctx context.Context, id, untilMS int64, note string) error {
	_, err := s.DB.ExecContext(ctx, `
		UPDATE session_wakeups
		   SET expire_ms = MAX(expire_ms, ? + ?), note = ?
		 WHERE id = ? AND outcome = ''`, untilMS, RequestGrace.Milliseconds(), note, id)
	return err
}

// ResolveWakeup ends a promise one way or another.
func (s *Store) ResolveWakeup(ctx context.Context, id int64, outcome string, nowMS int64, note string) error {
	_, err := s.DB.ExecContext(ctx, `
		UPDATE session_wakeups
		   SET outcome = ?, resolved_ms = ?, note = ?
		 WHERE id = ? AND outcome = ''`,
		outcome, nowMS, note, id)
	return err
}

// TouchWakeup records a failed attempt without ending the promise.
//
// Kept pending on purpose. The common reason a due promise cannot be
// delivered is that the machine is between states (the session's socket is
// there but not answering, the registry is mid-write), and the next tick is a
// minute away. Giving up on the first refusal would turn a transient miss into
// a broken promise; expire_ms is what eventually stops the retrying.
func (s *Store) TouchWakeup(ctx context.Context, id int64, note string) error {
	_, err := s.DB.ExecContext(ctx, `
		UPDATE session_wakeups
		   SET attempts = attempts + 1, note = ?
		 WHERE id = ? AND outcome = ''`, note, id)
	return err
}

// CancelWakeups resolves every pending promise, or only those for one
// session. What `bloodhound wakeups clear` calls, and the escape hatch for
// anyone who does not want to be written to after all.
func (s *Store) CancelWakeups(ctx context.Context, sessionUUID string, nowMS int64) (int64, error) {
	var (
		res sql.Result
		err error
	)
	if sessionUUID == "" {
		res, err = s.DB.ExecContext(ctx, `
			UPDATE session_wakeups
			   SET outcome = ?, resolved_ms = ?, note = 'cancelled by hand'
			 WHERE outcome = ''`, WakeupExpired, nowMS)
	} else {
		res, err = s.DB.ExecContext(ctx, `
			UPDATE session_wakeups
			   SET outcome = ?, resolved_ms = ?, note = 'cancelled by hand'
			 WHERE outcome = '' AND session_uuid = ?`, WakeupExpired, nowMS, sessionUUID)
	}
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// PruneWakeups drops resolved promises older than the cutoff. Pending ones
// are never touched, however old: a promise still waiting is the one thing in
// this table that is not history.
func (s *Store) PruneWakeups(ctx context.Context, cutoffMS int64) (int64, error) {
	res, err := s.DB.ExecContext(ctx, `
		DELETE FROM session_wakeups
		 WHERE outcome <> '' AND COALESCE(resolved_ms, armed_ms) < ?`, cutoffMS)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}
