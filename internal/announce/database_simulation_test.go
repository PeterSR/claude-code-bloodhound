package announce

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	ccsock "github.com/PeterSR/claude-code-socket-transport"

	"github.com/PeterSR/claude-code-bloodhound/internal/store"
	"github.com/PeterSR/claude-code-bloodhound/internal/usage"
)

// databaseTimeline runs one account through the real pass: readings, refusals and
// wakeups in a database, and a session that listens. It looks every five minutes,
// after each reading, and opens the database anew now and then. This file knows
// nothing of how the pass decides, so that it also runs on versions before.
type databaseTimeline struct {
	t       *testing.T
	s       *store.Store
	sess    ccsock.Session
	r       *rand.Rand
	windows map[string][]trueWindow
	opt     Options
	// extra is when extra usage starts to pay for the week, in minutes, or 0 for
	// never. Then nothing of it is refused, and sessions go on working.
	extra int64
	// silent says that nobody tries again once the week is shut, so that nothing
	// is refused and an answer that was begun before is the last thing to see.
	silent bool
	// hundreds are the readings that showed the week full.
	hundreds []int64
	// served are the turns of other sessions.
	served []int64
	// asks makes a request now and then, when it is set.
	asks func(d *databaseTimeline, t int64)
	// sent is called for every message.
	sent func(t int64, text string)
	// promised is called for every promise.
	promised func(t int64, bucket string, window int)
}

func (d *databaseTimeline) reading(t int64) {
	five, week := windowAt(d.windows["session"], t), windowAt(d.windows["week"], t)
	r := usage.Result{OK: true, Source: usage.SourceAPI, FetchedAt: time.UnixMilli(clock(t))}
	shows := func(ws []trueWindow, i int) (*int, *time.Time) {
		if i < 0 {
			return nil, nil
		}
		end := ws[i].end
		if t < ws[i].corrected {
			end += ws[i].wrong
		}
		pct, at := min(100, int(ws[i].raw(t)+d.r.Float64())), time.UnixMilli(clock(end))
		if pct > 25 && chance(d.r, 0.004) {
			pct = d.r.IntN(4)
		}
		return &pct, &at
	}
	r.SessionPct, r.SessionResetAt = shows(d.windows["session"], five)
	r.WeekPct, r.WeekResetAt = shows(d.windows["week"], week)
	if r.WeekPct != nil && *r.WeekPct >= 100 {
		d.hundreds = append(d.hundreds, t)
	}
	if _, err := d.s.RecordUsage(d.t.Context(), 1, r, nil); err != nil {
		d.t.Fatal(err)
	}
	for bucket, p := range map[string]struct {
		pct *int
		end *time.Time
	}{"session": {r.SessionPct, r.SessionResetAt}, "week": {r.WeekPct, r.WeekResetAt}} {
		if p.pct == nil || *p.pct < 85 || p.end.Sub(r.FetchedAt) > armHorizon || !p.end.After(r.FetchedAt) || t/5%12 != 0 {
			continue
		}
		if err := armAt(d.t.Context(), d.s, d.sess, r.FetchedAt, armPlan{Bucket: bucket, At: *p.end, Reason: "why"}); err != nil {
			d.t.Fatal(err)
		}
		if d.promised != nil {
			d.promised(t, bucket, windowAt(d.windows[bucket], t))
		}
	}
}

// shut says that requests are refused because the week is full.
func (d *databaseTimeline) shut(t int64) bool {
	i := windowAt(d.windows["week"], t)
	return i >= 0 && d.windows["week"][i].raw(t) >= 100 && (d.extra == 0 || t < d.extra)
}

// turns are those of another session of the account, now and then. An answer that
// was begun before the week was full still ends after that.
func (d *databaseTimeline) turns(t int64) {
	if _, err := d.s.DB.Exec(`UPDATE accounts SET last_seen_ms = ? WHERE id = 1`, clock(t)+20000); err != nil {
		d.t.Fatal(err)
	}
	five, week := windowAt(d.windows["session"], t), windowAt(d.windows["week"], t)
	if five < 0 || week < 0 || d.windows["session"][five].raw(t) >= 100 || d.shut(t) && d.shut(t-9) || d.shut(t) && !d.silent && !chance(d.r, 0.5) ||
		!d.shut(t) && !chance(d.r, 0.1) {
		return
	}
	d.served = append(d.served, t)
	if _, err := d.s.DB.Exec(`INSERT INTO turns (session_uuid, turn_idx, ts, ts_unix_ms, model, input_tokens, output_tokens, cache_read,
		cache_create_5m, cache_create_1h, gap_s, classification, project, source_path_hash, account_id)
		VALUES ('other', ?, '', ?, 'some-model', 1, 1, 0, 0, 0, 0, 'normal', 'p', 'h', 1)`, t, clock(t)+20000); err != nil {
		d.t.Fatal(err)
	}
}

func (d *databaseTimeline) refusals(t int64) {
	for _, bucket := range []string{"session", "week", ""} {
		of := bucket
		if bucket == "" { // the limit of one model, say
			of = "week"
		}
		i := windowAt(d.windows[of], t)
		if i < 0 || !chance(d.r, 0.2) || of == "week" && (d.silent || d.extra > 0 && t >= d.extra) || bucket != "" && d.windows[of][i].raw(t) < 100 || bucket == "" && !chance(d.r, 0.05) {
			continue
		}
		if _, err := d.s.DB.Exec(`INSERT INTO quota_signals (session_uuid, ts_unix_ms, kind, bucket, reset_ts_unix_ms, account_id) VALUES (?, ?, 'rate_limited', ?, ?, 1)`,
			"x"+bucket, clock(t)-int64(d.r.IntN(240000)), bucket, clock(d.windows[of][i].end)); err != nil {
			d.t.Fatal(err)
		}
	}
}

func (d *databaseTimeline) run(length int64) {
	dark, off := spans(d.r, 3, 400), spans(d.r, 2, 600)
	for t := int64(0); t < length; t += 5 {
		if within(off, t) {
			continue
		}
		if chance(d.r, 0.01) {
			d.s.Close()
			s, err := store.Open(d.t.Context())
			if err != nil {
				d.t.Fatal(err)
			}
			d.s = s
		}
		if !within(dark, t) {
			d.reading(t)
		}
		d.turns(t)
		d.refusals(t)
		if d.asks != nil {
			d.asks(d, t)
		}
		opt := d.opt
		opt.Now = time.UnixMilli(clock(t) + 30000)
		rec := &recordingSender{}
		opt.Sender = rec
		st, err := Run(d.t.Context(), d.s, opt)
		if err != nil || len(st.Errors) > 0 {
			d.t.Fatal(err, st.Errors)
		}
		for _, text := range rec.sent {
			d.sent(t, text)
		}
	}
	d.s.Close()
}

func newDatabaseTimeline(t *testing.T, seed uint64) *databaseTimeline {
	d := &databaseTimeline{t: t, r: rand.New(rand.NewPCG(seed, 2)), windows: map[string][]trueWindow{}}
	d.s, _ = announceStore(t)
	d.sess = listening(t, "session-abc12345")
	d.opt.Gate = onMachine(t, d.sess)
	for _, b := range []string{"session", "week"} {
		d.windows[b], _ = trueWindows(d.r, b)
		if b == "week" { // near its end, which is where it matters
			shift := d.windows[b][0].end - 600 - d.r.Int64N(900)
			for i := range d.windows[b] {
				w := &d.windows[b][i]
				w.start, w.closes, w.end, w.corrected = w.start-shift, w.closes-shift, w.end-shift, 0
				if w.given > 0 {
					w.given = max(1, w.given-shift)
				}
			}
		}
	}
	return d
}

// The pass over a real database, with requests as well. Each wakeup goes out at
// most once and into no window that is full, unless it was full when it was asked
// for, and all of it still does when the database is opened anew.
func TestPassesOverADatabase(t *testing.T) {
	timelines := uint64(4)
	if testing.Short() {
		timelines = 1
	}
	sent := 0
	for seed := range timelines {
		d := newDatabaseTimeline(t, seed)
		d.asks = askInDatabase
		if seed%2 == 1 {
			d.extra = 1
		}
		notes := map[string]int{}
		d.sent = func(at int64, text string) {
			sent++
			for _, line := range strings.Split(text, "\n") {
				if _, note, ok := strings.Cut(line, "quoted: "); ok {
					if notes[note]++; notes[note] > 1 {
						t.Errorf("timeline %d, minute %d: %s was sent twice", seed, at, note)
					}
				}
			}
			if strings.Contains(text, "has reopened") && !slices.ContainsFunc([]string{"session", "week"}, func(b string) bool {
				return slices.ContainsFunc(d.windows[b], func(w trueWindow) bool { return w.closes > 0 && w.closes <= at })
			}) {
				t.Errorf("timeline %d, minute %d: nothing has reopened yet:\n%s", seed, at, text)
			}
		}
		d.run(2 * 1440)
	}
	if sent < int(timelines) {
		t.Errorf("only %d messages", sent)
	}
}

// roundedUp says that a week was read as full while it had some room left, and that
// an answer begun in that room ended long after. This looks like extra usage, and
// nothing that is recorded tells them apart until a request is refused.
func (d *databaseTimeline) roundedUp(t int64) bool {
	w := d.windows["week"][windowAt(d.windows["week"], t)]
	full := 0
	for _, h := range d.hundreds {
		if h < w.start || h > t {
			continue
		}
		if full++; full == 2 {
			return slices.ContainsFunc(d.served, func(s int64) bool { return s >= h+10 && w.raw(s-9) < 100 })
		}
	}
	return false
}

// Promises wait while the week is shut, and go out while extra usage pays for it.
func TestPromisesAndExtraUsage(t *testing.T) {
	timelines := uint64(24)
	if testing.Short() {
		timelines = 3
	}
	paid, rounded := 0, 0
	for seed := uint64(100); seed < 100+timelines; seed++ {
		d := newDatabaseTimeline(t, seed)
		switch seed % 3 {
		case 1:
			d.extra = 1
		case 2:
			d.extra = 1 + int64(seed*7919%2880)
		}
		d.silent = seed%2 == 0
		// The week fills up during the run and stays full.
		fills := 100 + d.r.Int64N(1500)
		week := trueWindow{closes: 3000 + d.r.Int64N(3000), rate: 0.05 + d.r.Float64()/2}
		week.start, week.end = fills-int64(100/week.rate), week.closes
		d.windows["week"] = []trueWindow{week}
		d.sent = func(at int64, text string) {
			if d.shut(at) && len(d.hundreds) == 0 {
				return // nobody looked since it filled up, so nobody could know
			}
			if d.shut(at) && d.silent && d.roundedUp(at) {
				rounded++
			} else if d.shut(at) {
				t.Errorf("timeline %d, minute %d: sent into a week that is shut:\n%s", seed, at, text)
			}
			if i := windowAt(d.windows["week"], at); i >= 0 && d.windows["week"][i].raw(at) >= 100 {
				paid++
			}
		}
		d.run(2 * 1440)
	}
	t.Logf("%d messages while extra usage paid, %d after rounding", paid, rounded)
	if paid == 0 && !testing.Short() {
		t.Error("nothing went out while extra usage paid")
	}
}
