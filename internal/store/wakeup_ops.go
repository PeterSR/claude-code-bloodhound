package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
)

// BucketTime is the bucket of a wakeup that waits for a moment on the clock
// rather than for a limit window.
const BucketTime = "at"

// MaxTimedWakeups bounds how many moments one session can wait for at a time.
// Windows need no bound: there is one wakeup for each.
const MaxTimedWakeups = 10

// MaxTimedPerHour bounds how often a session can have itself woken by the clock.
// Without it an agent that asks for the next wakeup whenever it is woken goes
// on forever.
const MaxTimedPerHour = 6

// RequestGrace is how long after its moment a wakeup the session asked for is
// still worth delivering. It is longer than a promise's, because the session is
// waiting for it: a laptop that was closed for the night still delivers it.
const RequestGrace = 24 * time.Hour

// PromiseGrace is how long after the window reopens a promise is still worth
// keeping. Past it the wakeup would arrive with a stale reason attached, so
// the promise is retired unkept rather than delivered late.
const PromiseGrace = 6 * time.Hour

// ErrTooManyWakeups is returned when a session waits for MaxTimedWakeups
// moments already.
var ErrTooManyWakeups = errors.New("too many wakeups are waiting for this session")

// ErrTooOften is returned for a moment that would be one more than
// MaxTimedPerHour.
var ErrTooOften = errors.New("too many wakeups for this session within an hour")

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
	// WakeupUnconfirmed: it was claimed for sending, and nothing confirmed that
	// it arrived. Either the send failed after the first byte could have been
	// written, or the process died in between. It may have been read, so it is
	// never sent again.
	WakeupUnconfirmed = "unconfirmed"
	// WakeupCancelled: the session or its user did not want it any more.
	WakeupCancelled = "cancelled"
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
	// SinceMS is when the window waited for was last seen running.
	SinceMS int64
	// PeakPct is its highest percentage since the wakeup was noted.
	PeakPct int
	// FullSessionMS and FullWeekMS are when the windows end that were full
	// already when the session asked, 0 for one that was not.
	FullSessionMS, FullWeekMS int64
	// FreeMS is when it can go out, as far as is known. The time from then to
	// ExpireMS is what is left of its grace.
	FreeMS int64
}

// Asked reports whether the session asked for this wakeup itself.
func (w SessionWakeup) Asked() bool { return w.AskedMS > 0 }

// Promised reports whether bloodhound promised this wakeup under pressure,
// which it can have done for one the session asked for as well.
func (w SessionWakeup) Promised() bool { return !w.Asked() || w.Reason != "" }

// Grace is how long after the first moment it could have gone out the wakeup is
// still worth sending.
func (w SessionWakeup) Grace() time.Duration {
	if w.Asked() {
		return RequestGrace
	}
	return PromiseGrace
}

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
// The same window of another account is another wakeup.
func (s *Store) ArmWakeup(ctx context.Context, w SessionWakeup) (int64, error) {
	if err := s.adoptWakeup(ctx, w); err != nil {
		return 0, err
	}
	if w.SinceMS == 0 {
		w.SinceMS = w.ArmedMS
	}
	res, err := s.DB.ExecContext(ctx, `
		INSERT INTO session_wakeups
		    (session_uuid, pid, cwd, bucket, reason, armed_ms, due_ms, expire_ms, account_id, since_ms, peak_pct, free_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (session_uuid, bucket, account_id) WHERE outcome = '' AND bucket <> 'at'
		DO UPDATE SET
		    pid        = excluded.pid,
		    cwd        = excluded.cwd,
		    reason     = excluded.reason,
		    due_ms     = excluded.due_ms,
		    since_ms   = excluded.since_ms,
		    peak_pct   = excluded.peak_pct,
		    attempts   = 0,
		    note       = '',
		    free_ms    = excluded.free_ms,
		    expire_ms  = CASE WHEN asked_ms > 0 THEN excluded.due_ms + ?
		                      ELSE excluded.expire_ms END`,
		w.SessionUUID, w.PID, w.Cwd, w.Bucket, w.Reason, w.ArmedMS, w.DueMS, w.ExpireMS, w.AccountID, w.SinceMS, w.PeakPct, w.DueMS, RequestGrace.Milliseconds())
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	return id, nil
}

// adoptWakeup names the account of a pending wakeup for the same window that was
// recorded without one, so that w refreshes it.
func (s *Store) adoptWakeup(ctx context.Context, w SessionWakeup) error {
	if w.AccountID == 0 || w.Bucket == BucketTime {
		return nil
	}
	_, err := s.DB.ExecContext(ctx, `
		UPDATE OR IGNORE session_wakeups SET account_id = ?
		 WHERE outcome = '' AND session_uuid = ? AND bucket = ? AND account_id = 0`,
		w.AccountID, w.SessionUUID, w.Bucket)
	return err
}

// timedTooOften reports whether one more wakeup at dueMS would make more than
// MaxTimedPerHour within some hour. Those that went out count by when they did,
// and several in one message count once.
func (s *Store) timedTooOften(ctx context.Context, sessionUUID string, dueMS int64) (bool, error) {
	const hour = int64(time.Hour / time.Millisecond)
	rows, err := s.DB.QueryContext(ctx, `
		SELECT DISTINCT CASE WHEN outcome = '' THEN due_ms ELSE resolved_ms END AS at
		  FROM session_wakeups
		 WHERE session_uuid = ? AND bucket = 'at' AND outcome IN ('', ?, ?)
		   AND at > ? AND at < ? AND at <> ?
		 ORDER BY at`,
		sessionUUID, WakeupDelivered, WakeupUnconfirmed, dueMS-hour, dueMS+hour, dueMS)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	moments := []int64{dueMS}
	for rows.Next() {
		var at int64
		if err := rows.Scan(&at); err != nil {
			return false, err
		}
		moments = append(moments, at)
	}
	slices.Sort(moments)
	for i := MaxTimedPerHour; i < len(moments); i++ {
		if moments[i]-moments[i-MaxTimedPerHour] < hour {
			return true, rows.Err()
		}
	}
	return false, rows.Err()
}

// RequestWakeup records that a session asked to be woken, and returns the
// wakeup as it now stands. Asking again for the same window, or the same
// moment, refreshes the one that is waiting. Its note stays when the new
// request has none.
func (s *Store) RequestWakeup(ctx context.Context, w SessionWakeup) (SessionWakeup, error) {
	target := `(session_uuid, bucket, account_id) WHERE outcome = '' AND bucket <> 'at'`
	if w.Bucket == BucketTime {
		target = `(session_uuid, due_ms, account_id) WHERE outcome = '' AND bucket = 'at'`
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
		often, err := s.timedTooOften(ctx, w.SessionUUID, w.DueMS)
		if err != nil {
			return SessionWakeup{}, err
		}
		if often {
			return SessionWakeup{}, ErrTooOften
		}
	}
	if err := s.adoptWakeup(ctx, w); err != nil {
		return SessionWakeup{}, err
	}
	if w.SinceMS == 0 {
		w.SinceMS = w.AskedMS
	}
	rows, err := s.queryWakeups(ctx, `
		INSERT INTO session_wakeups
		    (session_uuid, pid, cwd, bucket, armed_ms, due_ms, expire_ms,
		     account_id, asked_ms, ask_note, since_ms, peak_pct, full_session_ms, full_week_ms, free_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT `+target+`
		DO UPDATE SET
		    pid             = excluded.pid,
		    cwd             = excluded.cwd,
		    due_ms          = excluded.due_ms,
		    expire_ms       = excluded.expire_ms,
		    asked_ms        = excluded.asked_ms,
		    ask_note        = CASE WHEN excluded.ask_note <> '' THEN excluded.ask_note ELSE ask_note END,
		    since_ms        = excluded.since_ms,
		    peak_pct        = excluded.peak_pct,
		    full_session_ms = excluded.full_session_ms,
		    full_week_ms    = excluded.full_week_ms,
		    free_ms         = excluded.free_ms,
		    attempts        = 0,
		    note            = ''
		RETURNING `+wakeupColumns,
		w.SessionUUID, w.PID, w.Cwd, w.Bucket, w.AskedMS, w.DueMS, w.ExpireMS,
		w.AccountID, w.AskedMS, w.AskNote, w.SinceMS, w.PeakPct, w.FullSessionMS, w.FullWeekMS, w.DueMS)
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
	account_id, asked_ms, ask_note, since_ms, peak_pct, full_session_ms, full_week_ms, free_ms`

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
			&w.AccountID, &w.AskedMS, &w.AskNote,
			&w.SinceMS, &w.PeakPct, &w.FullSessionMS, &w.FullWeekMS, &w.FreeMS); err != nil {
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
		WakeupCancelled, nowMS, id, sessionUUID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// UpdateWakeup writes down what a pass found out about a pending wakeup: the end
// its window has now, until when it is worth sending, and why it waits. It does
// nothing when the wakeup is not what it was before any more.
func (s *Store) UpdateWakeup(ctx context.Context, before, now SessionWakeup) error {
	_, err := s.DB.ExecContext(ctx, `
		UPDATE session_wakeups
		   SET due_ms = ?, since_ms = ?, peak_pct = ?, expire_ms = ?, free_ms = ?, attempts = ?, note = ?
		 WHERE id = ? AND due_ms = ? AND asked_ms = ? AND outcome = ''`,
		now.DueMS, now.SinceMS, now.PeakPct, now.ExpireMS, now.FreeMS, now.Attempts, now.Note, before.ID, before.DueMS, before.AskedMS)
	return err
}

// ClaimWakeups takes wakeups for sending, and returns those it got.
//
// It comes before the first byte, because afterwards nobody can tell whether the
// session read it. What is claimed is out of everybody else's reach for good:
// another pass at the same time, and every later one if this process dies. Only
// UnclaimWakeups brings it back. A wakeup that was cancelled, asked for again or
// moved since it was read is not claimed as it was.
func (s *Store) ClaimWakeups(ctx context.Context, ws []SessionWakeup, nowMS int64) ([]SessionWakeup, error) {
	if len(ws) == 0 {
		return nil, nil
	}
	args := []any{WakeupUnconfirmed, nowMS}
	var same []string
	for _, w := range ws {
		same = append(same, `(id = ? AND due_ms = ? AND asked_ms = ?)`)
		args = append(args, w.ID, w.DueMS, w.AskedMS)
	}
	got, err := s.queryWakeups(ctx, `
		UPDATE session_wakeups
		   SET outcome = ?, resolved_ms = ?, note = 'the send did not finish'
		 WHERE outcome = '' AND (`+strings.Join(same, " OR ")+`)
		RETURNING `+wakeupColumns, args...)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(got, func(a, b SessionWakeup) int {
		return cmp.Or(cmp.Compare(a.DueMS, b.DueMS), cmp.Compare(a.ID, b.ID))
	})
	return got, nil
}

// SettleWakeup says how the send of a claimed wakeup ended: WakeupDelivered, or
// WakeupUnconfirmed with what went wrong.
func (s *Store) SettleWakeup(ctx context.Context, id int64, outcome, note string) error {
	_, err := s.DB.ExecContext(ctx, `
		UPDATE session_wakeups SET outcome = ?, note = ?
		 WHERE id = ? AND outcome = ?`, outcome, note, id, WakeupUnconfirmed)
	return err
}

// UnclaimWakeup makes a claimed wakeup wait again. Only for one of which
// certainly nothing was sent. If the session asked for the same one meanwhile,
// that one waits already.
func (s *Store) UnclaimWakeup(ctx context.Context, id int64, note string) error {
	if _, err := s.DB.ExecContext(ctx, `
		UPDATE OR IGNORE session_wakeups
		   SET outcome = '', resolved_ms = NULL, attempts = attempts + 1, note = ?
		 WHERE id = ? AND outcome = ?`, note, id, WakeupUnconfirmed); err != nil {
		return err
	}
	return s.SettleWakeup(ctx, id, WakeupSuperseded, "asked for again while it was being sent")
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
			 WHERE outcome = ''`, WakeupCancelled, nowMS)
	} else {
		res, err = s.DB.ExecContext(ctx, `
			UPDATE session_wakeups
			   SET outcome = ?, resolved_ms = ?, note = 'cancelled by hand'
			 WHERE outcome = '' AND session_uuid = ?`, WakeupCancelled, nowMS, sessionUUID)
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
