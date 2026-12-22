package announce

import (
	"testing"
	"time"

	"github.com/PeterSR/claude-code-bloodhound/internal/store"
)

const minute = int64(time.Minute / time.Millisecond)

// clock is a moment in minutes after some noon.
func clock(m int64) int64 { return 1767700800000 + m*minute }

func win(seen, end int64, full bool, pct, prev int) store.Window {
	return store.Window{SeenMS: clock(seen), EndMS: clock(end), Full: full, Pct: pct, PrevPct: prev}
}

func TestReopened(t *testing.T) {
	none := func(seen int64) store.Window { return store.Window{SeenMS: clock(seen), Pct: -1, PrevPct: -1} }
	// All of them wait for a window that ends at 120, was last seen at 0 and
	// reached 90% since the wakeup was noted.
	for _, c := range []struct {
		name string
		win  store.Window
		now  int64
		want string
		due  int64
	}{
		{"no evidence", store.Window{}, 119, "", 120},
		{"no evidence, and the clock passes the end", store.Window{}, 120, shouldHave, 120},
		{"nothing new", win(0, 120, false, 90, 90), 60, "", 120},
		{"nothing new, and the clock passes the end", win(0, 120, false, 90, 90), 121, shouldHave, 120},
		{"evidence from before", win(-5, 400, false, 90, 90), 60, "", 120},
		{"it still runs", win(50, 121, false, 91, 90), 60, "", 121},
		{"it still runs and is full", win(50, 120, true, 100, 91), 60, "", 120},
		{"its end passed after it was last read", win(115, 120, false, 95, 95), 121, shouldHave, 120},
		{"it ends later now", win(50, 180, false, 91, 90), 125, "", 180},
		{"it ends earlier now", win(50, 80, false, 91, 90), 60, "", 80},
		{"it ends earlier now, and that has passed", win(50, 55, false, 91, 90), 60, shouldHave, 55},
		{"another window", win(50, 340, false, 1, -1), 60, hasReopened, 120},
		{"another window that is full", win(50, 340, true, 100, -1), 60, hasReopened, 120},
		{"another window that has ended too", win(50, 340, false, 1, -1), 400, hasReopened, 120},
		{"the window after it", win(123, 420, false, 0, -1), 124, hasReopened, 120},
		{"no window", none(50), 60, hasReopened, 120},
		{"read after its end, and it still shows the old window", win(121, 120, false, 90, 90), 122, shouldHave, 120},
		{"3% with the same end, twice", win(50, 120, false, 3, 3), 60, "has room again: it was read at 3%", 120},
		{"3% with the same end, once", win(50, 120, false, 3, 90), 60, "", 120},
		{"20 points lower", win(50, 120, false, 70, 69), 60, "has room again: it was read at 70%", 120},
		{"19 points lower", win(50, 120, false, 71, 71), 60, "", 120},
	} {
		w := store.SessionWakeup{Bucket: "session", DueMS: clock(120), SinceMS: clock(0), PeakPct: 90}
		got := reopened(&w, c.win, clock(c.now))
		if got != c.want || w.DueMS != clock(c.due) {
			t.Errorf("%s: %q, due at %d", c.name, got, (w.DueMS-clock(0))/minute)
		}
	}

	at := store.SessionWakeup{Bucket: store.BucketTime, DueMS: clock(10)}
	if reopened(&at, win(5, 300, true, 100, 100), clock(9)) != "" || reopened(&at, store.Window{}, clock(10)) == "" {
		t.Error("a time of the clock does not wait for the clock alone")
	}
}

// A window asked about in its first minutes, whose end is corrected a little.
func TestAYoungWindowIsNotTakenForANewOne(t *testing.T) {
	w := store.SessionWakeup{Bucket: "session", DueMS: clock(300), SinceMS: clock(1)}
	for _, r := range []struct{ seen, end int64 }{{2, 300}, {6, 304}, {11, 301}, {16, 297}} {
		if got := reopened(&w, win(r.seen, r.end, false, 1, 1), clock(r.seen)); got != "" || w.DueMS != clock(r.end) {
			t.Errorf("at %d: %q, due %d", r.seen, got, (w.DueMS-clock(0))/minute)
		}
	}
}

// Usage that was given back stays given back when the window fills again, and a
// peak that only one reading showed is none.
func TestRoomAgainOverSeveralPasses(t *testing.T) {
	type r struct {
		pct, prev int
		room      bool
	}
	for name, rs := range map[string][]r{
		"given back, and used again": {{50, 40, false}, {3, 50, false}, {3, 3, true}, {45, 3, true}},
		"one high misread":           {{41, 40, false}, {95, 41, false}, {41, 95, false}, {41, 41, false}},
		"corrected slowly by a few":  {{60, 60, false}, {58, 60, false}, {55, 58, false}, {52, 55, false}},
	} {
		w := store.SessionWakeup{Bucket: "session", DueMS: clock(300), SinceMS: clock(0), PeakPct: 40}
		for i, x := range rs {
			now := int64(5 * (i + 1))
			if got := reopened(&w, win(now, 300, false, x.pct, x.prev), clock(now)); (got != "") != x.room {
				t.Errorf("%s, reading %d: %q", name, i, got)
			}
		}
	}
}

func TestHolds(t *testing.T) {
	five, week := win(0, 120, true, 100, 100), win(0, 3000, true, 100, 100)
	open := win(0, 120, false, 40, 40)
	asked := store.SessionWakeup{AskedMS: clock(-60)}
	exempt := func(five, week int64) store.SessionWakeup {
		w := asked
		w.FullSessionMS, w.FullWeekMS = clock(five), clock(week)
		return w
	}
	for _, c := range []struct {
		name   string
		w      store.SessionWakeup
		l      limits
		bucket string
		until  int64
	}{
		{"nothing known", asked, limits{}, "", 0},
		{"open", asked, limits{session: open, week: open}, "", 0},
		{"the 5h window", asked, limits{session: five, week: open}, "session", 120},
		{"the week", asked, limits{session: open, week: week}, "week", 3000},
		{"both: the later end", asked, limits{session: five, week: week}, "week", 3000},
		{"its end has passed", asked, limits{session: win(-200, -1, true, 100, 100)}, "", 0},
		{"extra usage", asked, limits{session: five, week: week, extraUsage: true}, "", 0},
		{"low priority", asked, limits{session: five, week: open, lowPriority: true}, "", 0},
		{"low priority does not help with the week", asked, limits{session: five, week: week, lowPriority: true}, "week", 3000},
		{"full when it asked", exempt(120, 3000), limits{session: five, week: week}, "", 0},
		{"only the week was full when it asked", func() store.SessionWakeup { w := exempt(0, 3000); w.FullSessionMS = 0; return w }(), limits{session: five, week: week}, "session", 120},
		{"full when it asked, and the end was corrected", exempt(120, 2000), limits{week: week}, "", 0},
		{"the window after the one that was full when it asked", exempt(-50, 3000), limits{session: win(0, 250, true, 100, 100)}, "session", 250},
		{"a promise is not exempt", store.SessionWakeup{FullWeekMS: clock(3000)}, limits{week: week}, "week", 3000},
	} {
		bucket, until := c.l.holds(c.w, clock(0))
		if bucket != c.bucket || c.until != 0 && until != clock(c.until) || c.until == 0 && until != 0 {
			t.Errorf("%s: %q until %d", c.name, bucket, (until-clock(0))/minute)
		}
	}
}

func TestStandAndExpiry(t *testing.T) {
	day := int64(24 * 60)
	full := limits{week: win(0, 5000, true, 100, 100)}
	for _, c := range []struct {
		name        string
		opened      string
		attempts    int
		free        int64 // the first moment it could go out, as far as known before
		l           limits
		now         int64
		held, stale bool
		expires     int64
	}{
		{"still waiting", "", 0, 120, limits{}, 60, false, false, 120 + day},
		{"still waiting, and the week is full until later", "", 0, 120, full, 60, false, false, 5000 + day},
		{"still waiting, an attempt was made too early", "", 3, 10, limits{}, 60, false, false, 120 + day},
		{"on time", hasReopened, 0, 120, limits{}, 121, false, false, 120 + day},
		{"early", hasReopened, 0, 120, limits{}, 60, false, false, 60 + day},
		{"held", hasReopened, 0, 120, full, 130, true, false, 5000 + day},
		{"held, ten minutes after it could have gone out", hasReopened, 1, 120, full, 130, true, false, 5000 + day - 10},
		{"held on, and the week ends earlier now", hasReopened, 1, 6000, full, 4000, true, false, 5000 + day},
		{"the machine was off during the hold, and all of it is over", hasReopened, 0, 5000, limits{}, 5000 + day, false, false, 5000 + day},
		{"a day later", hasReopened, 0, 120, limits{}, 120 + day, false, false, 120 + day},
		{"more than a day later", hasReopened, 0, 120, limits{}, 121 + day, false, true, 120 + day},
		{"the hold ended early", hasReopened, 1, 6000, limits{}, 4000, false, false, 4000 + day},
		{"the hold ended, and nobody was there for a day before and after it", hasReopened, 1, 5000 - day, limits{}, 5001, false, true, 5000},
	} {
		w := store.SessionWakeup{Bucket: "session", AskedMS: clock(0), DueMS: clock(120), FreeMS: clock(c.free), ExpireMS: clock(c.free + day), Attempts: c.attempts}
		st := stand(w, c.opened, c.l, time.UnixMilli(clock(c.now)))
		if st.held != c.held || st.stale != c.stale || st.ExpireMS != clock(c.expires) || (st.Note != "") != (c.l == full) {
			t.Errorf("%s: held %v, stale %v, expires %d, note %q", c.name, st.held, st.stale, (st.ExpireMS-clock(0))/minute, st.Note)
		}
	}
	promise := store.SessionWakeup{Bucket: "session", DueMS: clock(0), FreeMS: clock(0), ExpireMS: clock(360)}
	if stand(promise, shouldHave, limits{}, time.UnixMilli(clock(360))).stale || !stand(promise, shouldHave, limits{}, time.UnixMilli(clock(361))).stale {
		t.Error("a promise is not kept for six hours")
	}
}

// The grace runs only while the wakeup can go out, over any number of holds. So
// it is not lost to them, and still runs out when the session never comes back.
func TestHoldsStopTheGrace(t *testing.T) {
	w := store.SessionWakeup{Bucket: "session", AskedMS: clock(0), DueMS: clock(0), FreeMS: clock(0), ExpireMS: clock(24 * 60)}
	free := 0
	for m := int64(1); m < 20*24*60; m++ {
		day := m / (24 * 60)
		l := limits{}
		if m%(24*60) >= 6*60 { // six hours a day are not held
			l.week = win(m, (day+1)*24*60, true, 100, 100)
		}
		st := stand(w, hasReopened, l, time.UnixMilli(clock(m)))
		if w = st.SessionWakeup; st.stale {
			break
		}
		if !st.held {
			w.Attempts++
			free++
		}
	}
	if free < 24*60-5 || free > 24*60+5 {
		t.Errorf("expired after %d minutes in which it could go out", free)
	}
}
