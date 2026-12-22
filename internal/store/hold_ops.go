package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// WindowLength is how long a limit window is. Windows have a fixed end, so an
// end that is known gives the start as well.
func WindowLength(bucket string) time.Duration {
	if bucket == "week" {
		return 7 * 24 * time.Hour
	}
	return 5 * time.Hour
}

// Meter is what one usage reading said about one window.
type Meter struct {
	TSMS int64
	// Pct is -1 when the reading had none, or one that was marked as misread.
	Pct int
	// ResetMS is when the window ends, 0 when the reading did not say.
	ResetMS int64
	// Absent is set when the reading worked and showed no such window, which is
	// what an account looks like that has not used its next one yet.
	Absent bool
}

// Full reports whether the window is used up.
func (m Meter) Full() bool { return m.Pct >= 100 }

// meterColumn is the prefix of a window's columns in usage_observations.
func meterColumn(bucket string) string {
	if bucket == "week" {
		return "week"
	}
	return "session"
}

// MeterAt returns the newest reading of an account's window taken by atMS. ok is
// false when there is none.
func (s *Store) MeterAt(ctx context.Context, accountID int64, bucket string, atMS int64) (m Meter, ok bool, err error) {
	col := meterColumn(bucket)
	var (
		pct   sql.NullInt64
		valid bool
		reset sql.NullString
	)
	err = s.DB.QueryRowContext(ctx, `
		SELECT ts_unix_ms, `+col+`_pct, `+col+`_pct_valid, `+col+`_reset_ts
		  FROM usage_observations
		 WHERE account_id = ? AND parse_ok = 1 AND ts_unix_ms <= ?
		 ORDER BY ts_unix_ms DESC, id DESC LIMIT 1`, accountOr1(accountID), atMS).Scan(&m.TSMS, &pct, &valid, &reset)
	if errors.Is(err, sql.ErrNoRows) {
		return Meter{}, false, nil
	}
	if err != nil {
		return Meter{}, false, err
	}
	m.Pct = -1
	if pct.Valid && valid {
		m.Pct = int(pct.Int64)
	}
	if t, err := time.Parse(time.RFC3339, reset.String); err == nil {
		m.ResetMS = t.UnixMilli()
	}
	m.Absent = !pct.Valid && !reset.Valid
	return m, true, nil
}

// Block is a reason to expect that a request would be turned away.
type Block struct {
	// Bucket is the window that is used up, "" when a refusal did not say.
	Bucket string
	// AtMS is when that was seen, UntilMS when the window reopens.
	AtMS, UntilMS int64
	// Meter is set when a reading showed it, rather than a refused request.
	Meter bool
}

// Blocks returns what stands against requests of a session at nowMS: for each
// window the newest refusal whose reset is ahead, unless the window was seen to
// reset after it, and each window the newest reading has at 100% with its reset
// ahead. Nothing stands against a session that is carried on extra usage, and
// low priority carries one through the 5h window.
func (s *Store) Blocks(ctx context.Context, accountID int64, sessionUUID string, nowMS int64) ([]Block, error) {
	v, err := s.QuotaNow(ctx, accountID, nowMS)
	if err != nil || v.UsingOverage {
		return nil, err
	}
	low := v.LowPriority(sessionUUID)
	out, err := s.refusals(ctx, accountID, nowMS)
	if err != nil {
		return nil, err
	}
	for _, bucket := range []string{"session", "week"} {
		m, ok, err := s.MeterAt(ctx, accountID, bucket, nowMS)
		if err != nil {
			return nil, err
		}
		if ok && m.Full() && m.ResetMS > nowMS {
			out = append(out, Block{Bucket: bucket, AtMS: m.TSMS, UntilMS: m.ResetMS, Meter: true})
		}
	}
	kept := out[:0]
	for _, b := range out {
		if !low || b.Bucket == "week" {
			kept = append(kept, b)
		}
	}
	return kept, nil
}

func (s *Store) refusals(ctx context.Context, accountID, nowMS int64) ([]Block, error) {
	rows, err := s.DB.QueryContext(ctx, `
		SELECT q.bucket, MAX(q.ts_unix_ms), q.reset_ts_unix_ms
		  FROM quota_signals q
		 WHERE q.kind = 'rate_limited' AND q.account_id = ?
		   AND q.ts_unix_ms <= ? AND q.reset_ts_unix_ms > ?
		   AND NOT EXISTS (
		       SELECT 1 FROM events e
		        WHERE e.kind = 'window.reset' AND e.bucket = q.bucket AND e.account_id = q.account_id
		          AND e.ts_unix_ms > q.ts_unix_ms AND e.ts_unix_ms <= ?)
		 GROUP BY q.bucket ORDER BY q.reset_ts_unix_ms`,
		accountOr1(accountID), nowMS, nowMS, nowMS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Block
	for rows.Next() {
		var b Block
		if err := rows.Scan(&b.Bucket, &b.AtMS, &b.UntilMS); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// HeldUntil is when requests of a session on an account can be expected to be
// accepted again, or 0 when nothing says that they are refused now.
//
// Only what was seen after sinceMS counts. A session that asked for a wakeup
// after it was refused was working when it asked. asked says that sinceMS is the
// moment of such a request, rather than of a promise, which proves nothing of
// the kind. Then a window that has been full without a break since before the
// request does not count either: another reading of 100% says nothing new.
func (s *Store) HeldUntil(ctx context.Context, accountID int64, sessionUUID string, sinceMS int64, asked bool, nowMS int64) (int64, error) {
	blocks, err := s.Blocks(ctx, accountID, sessionUUID, nowMS)
	if err != nil {
		return 0, err
	}
	var until int64
	for _, b := range blocks {
		if b.AtMS <= sinceMS {
			continue
		}
		if b.Meter && asked {
			same, err := s.fullThroughout(ctx, accountID, b, sinceMS)
			if err != nil {
				return 0, err
			}
			if same {
				continue
			}
		}
		until = max(until, b.UntilMS)
	}
	return until, nil
}

// fullThroughout reports whether the window b was full already at sinceMS and
// has been until b was seen: no reset, and no reading below 100% in between.
func (s *Store) fullThroughout(ctx context.Context, accountID int64, b Block, sinceMS int64) (bool, error) {
	before, ok, err := s.MeterAt(ctx, accountID, b.Bucket, sinceMS)
	if err != nil || !ok || !before.Full() {
		return false, err
	}
	if start := b.UntilMS - WindowLength(b.Bucket).Milliseconds(); start >= before.TSMS {
		return false, nil // the window after the one that was full
	}
	col := meterColumn(b.Bucket)
	var broken bool
	err = s.DB.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM usage_observations
		                WHERE account_id = ? AND parse_ok = 1 AND `+col+`_pct_valid = 1
		                  AND ts_unix_ms > ? AND ts_unix_ms < ? AND `+col+`_pct < 100)
		    OR EXISTS (SELECT 1 FROM events
		                WHERE kind = 'window.reset' AND bucket = ? AND account_id = ?
		                  AND ts_unix_ms > ? AND ts_unix_ms <= ?)`,
		accountOr1(accountID), sinceMS, b.AtMS,
		b.Bucket, accountOr1(accountID), sinceMS, b.AtMS).Scan(&broken)
	return !broken, err
}
