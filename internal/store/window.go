package store

import (
	"context"
	"time"
)

// What a limit window is now, from what was seen of it.
//
// Usage readings and refused requests are the evidence, and the newest counts.
// window.reset events are not: they are derived from the same readings, and are
// also written for a drop in the percentage of a window that goes on.

const (
	// sameEnd is how far apart two ends of one window can be read.
	sameEnd = int64(5 * time.Minute / time.Millisecond)
	// endGrid is how much earlier or later than the first request in it a
	// window can seem to begin. Ends are given in steps of ten minutes.
	endGrid = int64(10 * time.Minute / time.Millisecond)
	// GivenBack is how many points a percentage falls within one window when
	// the provider gives usage back. Less is noise, and so is a single reading.
	GivenBack = 20
	// evidenceRead bounds how much evidence is looked at.
	evidenceRead = 50
)

// WindowLength is how long a limit window is. Windows have a fixed end, so an
// end that is known gives the start as well.
func WindowLength(bucket string) time.Duration {
	if bucket == "week" {
		return 7 * 24 * time.Hour
	}
	return 5 * time.Hour
}

// Evidence is what one usage reading, or one refused request, says about one
// window.
type Evidence struct {
	SeenMS int64
	// Pct is -1 when the reading shows no such window, which is what an account
	// looks like that has not used its next one yet.
	Pct int
	// EndMS is when the window ends, 0 when that was not said.
	EndMS int64
	// Refused is set when a request was refused because of this window. There
	// is no percentage then.
	Refused bool
}

// Window is a limit window as the newest evidence shows it. The zero value is
// one that nothing is known about.
type Window struct {
	SeenMS int64
	// EndMS is 0 when there is no window: it has not begun yet.
	EndMS int64
	Full  bool
	// Pct and PrevPct are its two newest readings, -1 for one there is not.
	Pct, PrevPct int
}

// Running reports whether the window is open at nowMS.
func (w Window) Running(nowMS int64) bool { return w.EndMS > nowMS }

// SurePct is the percentage that its two newest readings both reached, because
// one can be misread, or 0 when there are not two.
func (w Window) SurePct() int { return max(0, min(w.Pct, w.PrevPct)) }

// WindowFrom reads a window from its evidence, newest first.
func WindowFrom(bucket string, evidence []Evidence) Window {
	usable, readings := make([]Evidence, 0, len(evidence)), make([]Evidence, 0, 4)
	for _, e := range evidence {
		unended := e.EndMS == 0 && (e.Refused || e.Pct > 0)
		if unended || e.EndMS-e.SeenMS > WindowLength(bucket).Milliseconds()+endGrid {
			continue // it does not say when the window ends, or misread that
		}
		usable = append(usable, e)
		if !e.Refused && len(readings) < cap(readings) {
			readings = append(readings, e)
		}
	}
	// pct is a reading of the window that e shows, -1 when it is of another.
	pct := func(i int, e Evidence) int {
		if i < len(readings) && readings[i].EndMS > 0 && e.EndMS > 0 && SameWindow(bucket, e, readings[i].EndMS, readings[i].SeenMS) {
			return readings[i].Pct
		}
		return -1
	}
	if len(readings) > 1 {
		// One reading that falls far is a misread until a second one agrees.
		first := readings[0]
		a, b, c := first.Pct, pct(1, first), pct(2, first)
		if b-a >= GivenBack && c-b < GivenBack {
			readings = readings[1:]
			for i, e := range usable {
				if e == first {
					usable = append(usable[:i:i], usable[i+1:]...)
					break
				}
			}
		}
	}
	if len(usable) == 0 {
		return Window{}
	}
	e := usable[0]
	w := Window{SeenMS: e.SeenMS, EndMS: e.EndMS, Full: e.Refused || e.Pct >= 100, Pct: pct(0, e), PrevPct: pct(1, e)}
	if !e.Refused && e.Pct == 99 {
		// The meter rounds, so this takes back no refusal.
		for _, o := range usable[1:] {
			if !near(o.EndMS, e.EndMS) || !o.Refused && o.Pct < 99 {
				break
			}
			w.Full = w.Full || o.Refused
		}
	}
	return w
}

func near(a, b int64) bool { return max(a, b)-min(a, b) <= sameEnd }

// SameWindow reports whether the window that e shows is the one that was expected
// to end at endMS and was running at runningMS. The same end makes it the same.
// Another end can have been corrected since, but a window that was running then
// has begun by then. And when the expected end is over, one that ends by most of a
// length later is the next window, even if its own end is misread by a little.
func SameWindow(bucket string, e Evidence, endMS, runningMS int64) bool {
	length := WindowLength(bucket).Milliseconds()
	if near(e.EndMS, endMS) {
		return true
	}
	return e.EndMS-length < runningMS-endGrid && (e.SeenMS < endMS || e.EndMS-endMS < length/2)
}

// Same is SameWindow for a window as it is known now.
func (w Window) Same(bucket string, endMS, runningMS int64) bool {
	return SameWindow(bucket, Evidence{SeenMS: w.SeenMS, EndMS: w.EndMS}, endMS, runningMS)
}

// WindowNow is a window of an account as it was known at nowMS.
func (s *Store) WindowNow(ctx context.Context, accountID int64, bucket string, nowMS int64) (Window, error) {
	col := "session"
	if bucket == "week" {
		col = "week"
	}
	// A refusal that names no window says nothing about any.
	rows, err := s.DB.QueryContext(ctx, `
		SELECT * FROM (
		    SELECT ts_unix_ms AS ts, COALESCE(`+col+`_pct, -1), COALESCE(`+col+`_reset_ts, ''), 0, 0 AS refused
		      FROM usage_observations
		     WHERE account_id = ? AND parse_ok = 1 AND ts_unix_ms <= ?
		       AND (`+col+`_pct IS NOT NULL AND `+col+`_pct_valid = 1 OR `+col+`_pct IS NULL AND `+col+`_reset_ts IS NULL)
		     ORDER BY ts_unix_ms DESC, id DESC LIMIT ?)
		UNION ALL
		SELECT * FROM (
		    SELECT ts_unix_ms, -1, '', reset_ts_unix_ms, 1
		      FROM quota_signals
		     WHERE kind = 'rate_limited' AND account_id = ? AND bucket = ? AND ts_unix_ms <= ?
		     ORDER BY ts_unix_ms DESC LIMIT ?)
		ORDER BY ts DESC, refused DESC`,
		accountOr1(accountID), nowMS, evidenceRead, accountOr1(accountID), bucket, nowMS, evidenceRead)
	if err != nil {
		return Window{}, err
	}
	defer rows.Close()
	var evidence []Evidence
	for rows.Next() {
		var (
			e   Evidence
			end string
		)
		if err := rows.Scan(&e.SeenMS, &e.Pct, &end, &e.EndMS, &e.Refused); err != nil {
			return Window{}, err
		}
		if t, err := time.Parse(time.RFC3339, end); err == nil {
			e.EndMS = t.UnixMilli()
		}
		evidence = append(evidence, e)
	}
	return WindowFrom(bucket, evidence), rows.Err()
}
