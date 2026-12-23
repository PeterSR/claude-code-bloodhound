package store

import (
	"context"
	"testing"
	"time"

	"github.com/PeterSR/claude-code-bloodhound/internal/usage"
)

const min64 = int64(time.Minute / time.Millisecond)

// at is a moment in minutes after some noon.
func at(m int64) int64 { return 1767700800000 + m*min64 }

func showed(m int64, pct int, end int64) Evidence {
	return Evidence{SeenMS: at(m), Pct: pct, EndMS: at(end)}
}
func turnedAway(m, end int64) Evidence {
	return Evidence{SeenMS: at(m), Pct: -1, EndMS: at(end), Refused: true}
}

func TestWindowFrom(t *testing.T) {
	unknown := Window{}
	none := func(m int64) Window { return Window{SeenMS: at(m), Pct: -1, PrevPct: -1} }
	is := func(m, end int64, full bool, pct, prev int) Window {
		return Window{SeenMS: at(m), EndMS: at(end), Full: full, Pct: pct, PrevPct: prev}
	}
	noEnd := func(e Evidence) Evidence { e.EndMS = 0; return e }
	for _, c := range []struct {
		name     string
		bucket   string
		evidence []Evidence // newest first
		want     Window
	}{
		{"nothing", "session", nil, unknown},
		{"a reading", "session", []Evidence{showed(0, 40, 60)}, is(0, 60, false, 40, -1)},
		{"the newest counts", "session", []Evidence{showed(5, 41, 60), showed(0, 40, 60)}, is(5, 60, false, 41, 40)},
		{"full by the meter", "session", []Evidence{showed(0, 100, 60)}, is(0, 60, true, 100, -1)},
		{"full by a refusal", "session", []Evidence{turnedAway(0, 60)}, is(0, 60, true, -1, -1)},
		{"a refusal, and the reading before it", "session", []Evidence{turnedAway(2, 60), showed(0, 97, 60)}, is(2, 60, true, 97, -1)},
		{"a refusal does not stand against a newer reading", "week", []Evidence{showed(5, 30, 600), turnedAway(0, 600)}, is(5, 600, false, 30, -1)},
		{"99 after a refusal is rounding", "session", []Evidence{showed(5, 99, 61), turnedAway(0, 60)}, is(5, 61, true, 99, -1)},
		{"99 again after that", "session", []Evidence{showed(10, 99, 60), showed(5, 99, 60), turnedAway(0, 60)}, is(10, 60, true, 99, 99)},
		{"99 without a refusal", "session", []Evidence{showed(5, 99, 60), showed(0, 98, 60)}, is(5, 60, false, 99, 98)},
		{"98 after a refusal", "session", []Evidence{showed(5, 98, 60), turnedAway(0, 60)}, is(5, 60, false, 98, -1)},
		{"99 of the window after the one that was refused", "session", []Evidence{showed(350, 99, 360), turnedAway(0, 60)}, is(350, 360, false, 99, -1)},
		{"no window", "session", []Evidence{{SeenMS: at(5), Pct: -1}, showed(0, 90, 60)}, none(5)},
		{"an unused window without an end", "session", []Evidence{{SeenMS: at(5)}, showed(0, 90, 60)}, none(5)},
		{"a percentage without an end is skipped", "session", []Evidence{noEnd(showed(5, 50, 0)), showed(0, 49, 60)}, is(0, 60, false, 49, -1)},
		{"a refusal without an end is skipped", "session", []Evidence{noEnd(turnedAway(5, 0)), showed(0, 49, 60)}, is(0, 60, false, 49, -1)},
		{"an end a day too far is a misread", "session", []Evidence{showed(5, 50, 1440), showed(0, 49, 60)}, is(0, 60, false, 49, -1)},
		{"only that", "session", []Evidence{showed(5, 50, 1440)}, unknown},
		{"ten minutes too far is not", "session", []Evidence{showed(0, 1, 310)}, is(0, 310, false, 1, -1)},
		{"eleven are", "session", []Evidence{showed(0, 1, 311)}, unknown},
		{"the week is longer", "week", []Evidence{showed(0, 1, 7*1440)}, is(0, 7*1440, false, 1, -1)},
		{"a week a year off", "week", []Evidence{showed(0, 1, 365*1440)}, unknown},
		{"the end has passed", "session", []Evidence{showed(0, 90, -5)}, is(0, -5, false, 90, -1)},
		{"one low reading is not believed", "session", []Evidence{showed(5, 3, 60), showed(0, 100, 60)}, is(0, 60, true, 100, -1)},
		{"two are", "session", []Evidence{showed(10, 3, 60), showed(5, 3, 60), showed(0, 100, 60)}, is(10, 60, false, 3, 3)},
		{"two that go on falling are", "session", []Evidence{showed(10, 3, 60), showed(5, 60, 60), showed(0, 100, 60)}, is(10, 60, false, 3, 60)},
		{"a small drop is no misread", "session", []Evidence{showed(5, 85, 60), showed(0, 100, 60)}, is(5, 60, false, 85, 100)},
		{"one low reading of another window is", "session", []Evidence{showed(5, 3, 305), showed(0, 100, 60)}, is(5, 305, false, 3, -1)},
	} {
		if got := WindowFrom(c.bucket, c.evidence); got != c.want {
			t.Errorf("%s:\n got %+v\nwant %+v", c.name, got, c.want)
		}
	}
}

func TestSameWindow(t *testing.T) {
	for _, c := range []struct {
		name                       string
		seen, end, before, running int64
		same                       bool
	}{
		{"the same end", 5, 60, 60, 0, true},
		{"the same end, off by a little", 5, 65, 60, 0, true},
		{"ends later now, and began long ago", 5, 180, 60, 0, true},
		{"ends later now, and that was read after its end", 62, 180, 60, 0, true},
		{"ends earlier now", 5, 20, 60, 0, true},
		{"began after it was seen", 63, 360, 60, 55, false},
		{"began at the end of the one before, to the minute", 63, 359, 60, 59, false},
		{"began at the end of the one before, and is read to end half an hour early", 63, 330, 60, 59, false},
		{"young, seen in its first minute", 6, 300, 300, 1, true},
		{"young, and the end corrected by a few minutes", 6, 304, 300, 1, true},
		{"an early reset right after it was seen, on the grid of ten minutes", 5, 295, 60, 0, false},
	} {
		if got := SameWindow("session", showed(c.seen, 50, c.end), at(c.before), at(c.running)); got != c.same {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// What the database holds is the evidence, and nothing of other accounts,
// windows or later moments.
func TestWindowNow(t *testing.T) {
	s, ctx := budgetStore(t)
	now := time.Now().Truncate(time.Second)
	ms := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	record := func(acct int64, d time.Duration, ok bool, five *int, end time.Duration, week int) {
		t.Helper()
		e, we := now.Add(end), now.Add(72*time.Hour)
		r := usage.Result{OK: ok, Source: usage.SourceAPI, FetchedAt: now.Add(d), SessionPct: five, WeekPct: &week, WeekResetAt: &we}
		if five != nil {
			r.SessionResetAt = &e
		}
		if _, err := s.RecordUsage(ctx, acct, r, nil); err != nil {
			t.Fatal(err)
		}
	}
	signal := func(acct int64, bucket string, d, end time.Duration) {
		t.Helper()
		if _, err := s.DB.ExecContext(context.Background(), `INSERT INTO quota_signals (session_uuid, ts_unix_ms, kind, bucket, reset_ts_unix_ms, account_id)
			VALUES (?, ?, 'rate_limited', ?, ?, ?)`, bucket, ms(d), bucket, ms(end), acct); err != nil {
			t.Fatal(err)
		}
	}
	pct := func(n int) *int { return &n }
	expect := func(what, bucket string, d time.Duration, want Window) {
		t.Helper()
		if got, err := s.WindowNow(ctx, 1, bucket, ms(d)); err != nil || got != want {
			t.Errorf("%s: %+v, %v, want %+v", what, got, err, want)
		}
	}
	h := time.Hour
	expect("nothing", "session", 0, Window{})
	record(1, -4*h, true, pct(50), h, 20)
	record(1, -3*h, false, pct(70), h, 20)
	record(2, -3*h, true, pct(80), 2*h, 20)
	signal(1, "", -2*h, 72*h)
	signal(2, "session", -h/2, 2*h)
	record(1, h, true, pct(1), 6*h, 21)
	expect("one good reading", "session", 0, Window{SeenMS: ms(-4 * h), EndMS: ms(h), Pct: 50, PrevPct: -1})
	expect("the week of it", "week", 0, Window{SeenMS: ms(-4 * h), EndMS: ms(72 * h), Pct: 20, PrevPct: -1})
	signal(1, "session", -h, h)
	expect("a refusal", "session", 0, Window{SeenMS: ms(-h), EndMS: ms(h), Full: true, Pct: 50, PrevPct: -1})
	expect("later", "session", h, Window{SeenMS: ms(h), EndMS: ms(6 * h), Pct: 1, PrevPct: -1})
	record(1, 2*h, true, nil, 0, 22)
	expect("no window", "session", 2*h, Window{SeenMS: ms(2 * h), Pct: -1, PrevPct: -1})
}

// Extra usage says nothing while it pays, but the turns go on.
func TestAFullWeekThatIsServedHoldsNothing(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	at := func(min int) int64 { return now.Add(time.Duration(min) * time.Minute).UnixMilli() }
	type login struct {
		dir     string
		min     int
		account int64
	}
	for _, c := range []struct {
		name     string
		readings map[int]int // minutes to percentages of the week
		turns    []int
		refused  []int
		seen     int // when the account was last seen signed in
		logins   []login
		change   string
		full     bool
	}{
		{name: "no turn", readings: map[int]int{-75: 100, -70: 100, -5: 100}, full: true},
		{name: "a turn since", readings: map[int]int{-75: 100, -70: 100, -5: 100}, turns: []int{-50}},
		{name: "a turn, and a day of readings since", readings: map[int]int{-1500: 100, -1495: 100, -5: 100, -10: 100}, turns: []int{-1400}},
		{name: "a turn from before it was full", readings: map[int]int{-75: 100, -70: 100}, turns: []int{-80}, full: true},
		{name: "an answer begun before it was full", readings: map[int]int{-75: 100, -70: 100}, turns: []int{-69, -61}, full: true},
		{name: "a turn after only one reading", readings: map[int]int{-75: 100, -5: 100}, turns: []int{-50}, full: true},
		{name: "one misread high reading long before", readings: map[int]int{-300: 100, -295: 60, -290: 60, -75: 100, -70: 100}, turns: []int{-200}, full: true},
		{name: "one misread low reading between", readings: map[int]int{-75: 100, -70: 100, -30: 2, -5: 100}, turns: []int{-50}},
		{name: "99 by rounding between", readings: map[int]int{-75: 100, -70: 99, -65: 99, -60: 100}, turns: []int{-40}},
		{name: "refused after the turn", readings: map[int]int{-75: 100, -70: 100}, turns: []int{-50}, refused: []int{-30}, full: true},
		{name: "refused, and another answer ended just after it", readings: map[int]int{-75: 100, -70: 100}, turns: []int{-50, -25}, refused: []int{-30}, full: true},
		{name: "extra usage switched on after the refusal", readings: map[int]int{-75: 100, -70: 100}, turns: []int{-10}, refused: []int{-30}},
		{name: "the refusal itself is written as a turn", readings: map[int]int{-75: 100, -70: 100}, turns: []int{-50}, change: `UPDATE turns SET model = '<synthetic>', output_tokens = 0`, full: true},
		{name: "a turn of another account", readings: map[int]int{-75: 100, -70: 100}, turns: []int{-50}, change: `UPDATE turns SET account_id = 2`, full: true},
		{name: "a turn after the account was last seen", readings: map[int]int{-75: 100, -70: 100}, turns: []int{-50}, seen: -52, full: true},
		{name: "a turn from just before the dir went to another account", readings: map[int]int{-75: 100, -70: 100}, turns: []int{-50},
			logins: []login{{"/a", 0, 1}, {"/b", 0, 1}, {"/a", -48, 2}}, full: true},
		{name: "a turn after that, in a dir that did not", readings: map[int]int{-75: 100, -70: 100}, turns: []int{-40},
			logins: []login{{"/a", 0, 1}, {"/b", 0, 1}, {"/a", -48, 2}}},
		{name: "a switch between two other accounts", readings: map[int]int{-75: 100, -70: 100}, turns: []int{-50},
			logins: []login{{"/a", 0, 1}, {"/b", 0, 2}, {"/b", -48, 3}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, ctx := budgetStore(t)
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := s.DB.ExecContext(ctx, q, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`UPDATE accounts SET last_seen_ms = ? WHERE id = 1`, at(c.seen))
			exec(`INSERT INTO accounts (id, account_uuid, org_uuid, first_seen_ms) VALUES (2, 'b', '', 0), (3, 'c', '', 0)`)
			five, end := 10, now.Add(72*time.Hour)
			for min, pct := range c.readings {
				seen := now.Add(time.Duration(min) * time.Minute)
				fiveEnd := seen.Add(time.Hour)
				if _, err := s.RecordUsage(ctx, 1, usage.Result{OK: true, Source: usage.SourceAPI, FetchedAt: seen,
					SessionPct: &five, SessionResetAt: &fiveEnd, WeekPct: &pct, WeekResetAt: &end}, nil); err != nil {
					t.Fatal(err)
				}
			}
			for i, min := range c.turns {
				exec(`INSERT INTO turns (session_uuid, turn_idx, ts, ts_unix_ms, model, input_tokens, output_tokens, cache_read,
					cache_create_5m, cache_create_1h, gap_s, classification, project, source_path_hash, account_id)
					VALUES ('s', ?, '', ?, 'some-model', 1, 1, 0, 0, 0, 0, 'normal', 'p', 'h', 1)`, i, at(min))
			}
			for _, min := range c.refused {
				exec(`INSERT INTO quota_signals (session_uuid, ts_unix_ms, kind, bucket, reset_ts_unix_ms, account_id)
					VALUES ('s', ?, 'rate_limited', 'week', ?, 1)`, at(min), end.UnixMilli())
			}
			for _, l := range c.logins {
				from := int64(0)
				if l.min != 0 {
					from = at(l.min)
				}
				exec(`INSERT INTO account_logins (config_dir, from_ms, account_id) VALUES (?, ?, ?)`, l.dir, from, l.account)
			}
			if c.change != "" {
				exec(c.change)
			}
			w, err := s.WindowNow(ctx, 1, "week", at(0))
			if err != nil || w.EndMS != end.UnixMilli() || w.Full != c.full {
				t.Errorf("%+v, %v, want full = %v", w, err, c.full)
			}
		})
	}
}
