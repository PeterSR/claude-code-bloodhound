package announce

import (
	"fmt"
	"math/rand/v2"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PeterSR/claude-code-bloodhound/internal/store"
)

// A simulation of whole timelines: windows as they really are, what is seen of
// them, and wakeups that are asked for and promised at random moments. What the
// pass does is compared with the truth, which it does not know. Time goes in
// minutes.

const (
	simAsking = 2 * 24 * 60  // for how long wakeups are asked for
	simLength = 14 * 24 * 60 // by when all of them have to be over
	simTail   = simLength + 60
)

// trueWindow is a window as it is. It closes early when the provider resets it.
type trueWindow struct {
	start, closes, end int64
	rate               float64 // points a minute
	given              int64   // when the usage was given back, 0 for never
	// wrong is how far off its end is shown until corrected.
	wrong, corrected int64
}

func (w trueWindow) raw(t int64) float64 {
	if w.given > 0 && t >= w.given {
		return min(100, 1+w.rate*float64(t-w.given)/4)
	}
	return min(100, w.rate*float64(t-w.start))
}

// seen is a piece of evidence with the truth about it.
type seen struct {
	store.Evidence
	window         int // which true window it is of, -1 for none
	misread        bool
	given          bool // after the usage was given back
	lowInTheMiddle bool
}

type simAccount struct {
	windows map[string][]trueWindow
	seen    map[string][]seen // oldest first
	late    map[string][]seen // refusals that were not ingested yet
	now     map[string]store.Window
	extra   bool
	buffer  []store.Evidence
}

type simRow struct {
	// misled is set for a promise made after a percentage that was misread. It is
	// right to take that back when two readings show the room there is.
	misled bool
	store.SessionWakeup
	acct      int
	window    int   // the true window it waits for
	askedAt   int64 // minutes
	fullAsked map[string]int
	allowed   int64 // for how many passes it could have gone out
	first     int64 // since when, -1 for not
	could     int64 // for how many minutes in all
	over      int64 // for how many minutes of passes that was more than its grace
}

type simStats struct {
	timelines, asked, promised, sent, reopened, clock, room, held, carried, expired int
}

func (s *simStats) add(o simStats) {
	s.timelines++
	s.asked += o.asked
	s.promised += o.promised
	s.sent += o.sent
	s.reopened += o.reopened
	s.clock += o.clock
	s.room += o.room
	s.held += o.held
	s.carried += o.carried
	s.expired += o.expired
}

func simBuckets() []string { return []string{"session", "week"} }

func chance(r *rand.Rand, p float64) bool { return r.Float64() < p }

// trueWindows are those of one bucket, and spans without any readings.
func trueWindows(r *rand.Rand, bucket string) (out []trueWindow, dark [][2]int64) {
	length := store.WindowLength(bucket).Milliseconds() / minute
	for t := -r.Int64N(length); t < simTail; {
		w := trueWindow{start: t, end: t + length, closes: t + length}
		w.rate = (10 + r.Float64()*240) / float64(length)
		if bucket == "week" {
			w.rate = (10 + r.Float64()*140) / float64(length)
		}
		if chance(r, 0.12) {
			w.closes = t + 6 + r.Int64N(length-10)
		}
		if g := t + length/4 + r.Int64N(length/2); chance(r, 0.15) && g < w.closes && w.raw(g) > 30 {
			w.given = g
		}
		switch {
		case chance(r, 0.1): // by a few minutes, at any age
			w.wrong, w.corrected = r.Int64N(9)-4, t+r.Int64N(length)
		case chance(r, 0.1):
			// By a lot. Not in its first minutes: nothing tells a window that was
			// just seen to begin, and then ends later, from another one.
			w.wrong, w.corrected = 6+r.Int64N(55), t+length/8+r.Int64N(length/2)
			if chance(r, 0.5) {
				w.wrong = -w.wrong
			}
			dark = append(dark, [2]int64{t, t + 16})
		}
		out = append(out, w)
		t = w.closes
		if chance(r, 0.4) {
			t += r.Int64N(length / 3)
		}
	}
	return out, dark
}

func windowAt(ws []trueWindow, t int64) int {
	for i, w := range ws {
		if t >= w.start && t < w.closes {
			return i
		}
	}
	return -1
}

// spans are times during which something is away.
func spans(r *rand.Rand, n int, longest int64) (out [][2]int64) {
	for range r.IntN(n + 1) {
		from := r.Int64N(simAsking + 1440)
		out = append(out, [2]int64{from, from + 1 + r.Int64N(longest)})
	}
	return out
}

func within(s [][2]int64, t int64) bool {
	return slices.ContainsFunc(s, func(x [2]int64) bool { return t >= x[0] && t < x[1] })
}

type simulation struct {
	r        *rand.Rand
	accounts []*simAccount
	rows     []*simRow
	stats    simStats
	fault    string
	log      []string
	nextID   int64
}

func (m *simulation) failf(t int64, w *simRow, format string, args ...any) {
	if m.fault == "" {
		m.fault = fmt.Sprintf("minute %d, #%d %s of %s asked %d (since %d, due %d): ", t, w.ID, w.Bucket, w.SessionUUID, w.askedAt,
			(w.SinceMS-clock(0))/minute, (w.DueMS-clock(0))/minute) + fmt.Sprintf(format, args...)
	}
}

// look brings what is known of a window up to date.
func (a *simAccount) look(bucket string, t int64) {
	evidence := a.buffer[:0]
	for _, e := range slices.Backward(a.seen[bucket]) {
		if evidence = append(evidence, e.Evidence); len(evidence) == 50 {
			break
		}
	}
	a.buffer = evidence
	a.now[bucket] = store.WindowFrom(bucket, evidence)
}

// observe adds what a reading and the requests of this minute show.
func (m *simulation) observe(a *simAccount, t int64, on, poll bool) {
	r := m.r
	for _, bucket := range simBuckets() {
		ws, changed := a.windows[bucket], false
		i := windowAt(ws, t)
		shows := func(e *seen) {
			w := ws[i]
			end := w.end
			if t < w.corrected {
				end += w.wrong
			}
			e.EndMS = clock(end) + r.Int64N(60000) - 30000
			e.given = w.given > 0 && t >= w.given
		}
		if poll {
			e := seen{Evidence: store.Evidence{SeenMS: clock(t), Pct: -1}, window: i}
			list := a.seen[bucket]
			var before seen
			if n := len(list); n > 0 {
				before = list[n-1]
				if before.lowInTheMiddle && before.window == i {
					// The next reading shows that it was misread.
					list = list[:n-1]
					a.seen[bucket] = list
				}
			}
			if i >= 0 {
				raw := ws[i].raw(t)
				shows(&e)
				e.Pct = max(0, min(100, int(raw+r.Float64())))
				if raw < 100 && e.Pct == 100 && chance(r, 0.5) {
					e.Pct = 99
				}
				if !before.misread {
					switch x := r.Float64(); {
					case x < 0.004 && e.Pct > 25 && a.readIn(bucket, i):
						e.Pct, e.misread, e.lowInTheMiddle = r.IntN(4), true, true
					case x < 0.006 && e.Pct < 60:
						e.Pct, e.misread = 70+r.IntN(29), true
					case x < 0.008:
						e.EndMS, e.misread = e.EndMS+1440*minute*365, true
					}
				}
			} else if chance(r, 0.5) {
				e.Pct = 0
			}
			a.seen[bucket] = append(a.seen[bucket], e)
			changed = true
		}
		if on && i >= 0 && !a.extra && ws[i].raw(t) >= 100 && chance(r, 0.03) {
			// A session tries, and is refused. A refusal that names no window is
			// never evidence. It is known when it is ingested.
			if chance(r, 0.7) {
				e := seen{Evidence: store.Evidence{SeenMS: clock(t) + 1, Pct: -1, Refused: true}, window: i}
				shows(&e)
				e.EndMS = clock(ws[i].end)
				a.late[bucket] = append(a.late[bucket], e)
			}
		}
		if on && len(a.late[bucket]) > 0 && t%10 == 0 {
			a.seen[bucket] = append(a.seen[bucket], a.late[bucket]...)
			slices.SortStableFunc(a.seen[bucket], func(x, y seen) int { return int(x.SeenMS - y.SeenMS) })
			a.late[bucket], changed = nil, true
		}
		if changed {
			a.look(bucket, t)
		}
	}
}

// readIn reports whether the last reading was of that window. A misread low after
// nothing but refusals looks like a reading that contradicts them.
func (a *simAccount) readIn(bucket string, window int) bool {
	for _, e := range slices.Backward(a.seen[bucket]) {
		if !e.Refused {
			return e.window == window
		}
	}
	return false
}

// good is the evidence that is not misread, newest first.
func (a *simAccount) good(bucket string) func(func(seen) bool) {
	return func(yield func(seen) bool) {
		for _, e := range slices.Backward(a.seen[bucket]) {
			far := e.EndMS-e.SeenMS > store.WindowLength(bucket).Milliseconds()+10*minute
			if !e.misread && !far && !yield(e) {
				return
			}
		}
	}
}

// shut says which true window the newest evidence shows to be running and full,
// or -1. It is written from the rule, and not from the code.
func (a *simAccount) shut(bucket string, t int64) int {
	first := seen{window: -1}
	for _, e := range slices.Backward(a.seen[bucket]) {
		// A percentage can be misread and still show that another window runs.
		if e.EndMS-e.SeenMS <= store.WindowLength(bucket).Milliseconds()+10*minute {
			first.window = e.window
			break
		}
	}
	for e := range a.good(bucket) {
		if first.SeenMS == 0 {
			runs := first.window
			if first = e; e.window != runs || e.window < 0 || e.EndMS <= clock(t) || !e.Refused && e.Pct < 99 {
				return -1
			}
			if e.Refused || e.Pct == 100 {
				return e.window
			}
			continue
		}
		if e.window != first.window || !e.Refused && e.Pct < 99 {
			return -1
		}
		if e.Refused {
			return first.window
		}
	}
	return -1
}

// open says whether the evidence shows that the window a row waits for is over,
// or leaves it to a clock that has passed its end.
func (a *simAccount) open(w *simRow, t int64) bool {
	if w.Bucket == store.BucketTime {
		return w.DueMS <= clock(t)
	}
	newest := seen{}
	for e := range a.good(w.Bucket) {
		newest = e
		break
	}
	if newest.SeenMS < clock(w.askedAt)-10*minute {
		return w.DueMS <= clock(t)
	}
	if newest.window != w.window || newest.EndMS <= clock(t) {
		return newest.SeenMS > w.SinceMS || w.DueMS <= clock(t)
	}
	if !newest.given {
		return false
	}
	// Given back: two readings that are at least 20 below two before them.
	var after []int
	var before int
	for e := range a.good(w.Bucket) {
		switch {
		case e.window != w.window:
			return false
		case e.Refused:
		case e.given:
			after = append(after, e.Pct)
		case before == 0: // the last before it
			before = 1
		default:
			n := len(after)
			return e.SeenMS >= clock(w.askedAt) && n >= 2 && e.Pct-max(after[n-1], after[n-2]) >= store.GivenBack
		}
	}
	return false
}

func (m *simulation) note(row *simRow, t int64) {
	m.nextID++
	row.ID, row.askedAt, row.first, row.could, row.over = m.nextID, t, -1, 0, 0
	for i, o := range m.rows {
		if o.SessionUUID == row.SessionUUID && o.Bucket == row.Bucket && (o.Bucket != store.BucketTime || o.DueMS == row.DueMS) {
			if o.Asked() && !row.Asked() {
				row.AskedMS, row.FullSessionMS, row.FullWeekMS, row.fullAsked = o.AskedMS, o.FullSessionMS, o.FullWeekMS, o.fullAsked
				row.FreeMS, row.ExpireMS = row.DueMS, row.DueMS+row.Grace().Milliseconds()
			}
			if row.Reason == "" {
				row.Reason = o.Reason
			}
			m.rows[i] = row
			return
		}
	}
	m.rows = append(m.rows, row)
}

// ask does what Desk.wake does, promise what arm does.
func (m *simulation) ask(session string, acct int, t int64) {
	a, r := m.accounts[acct], m.r
	bucket := []string{"session", "session", "week", store.BucketTime}[r.IntN(4)]
	row := &simRow{acct: acct, window: -1, fullAsked: map[string]int{}}
	row.SessionUUID, row.Bucket, row.AccountID, row.AskedMS = session, bucket, int64(acct+1), clock(t)
	if bucket == store.BucketTime {
		row.DueMS = clock(t + 1 + r.Int64N(1200))
	} else {
		win := a.now[bucket]
		if !win.Running(clock(t)) {
			return
		}
		row.DueMS, row.SinceMS, row.PeakPct = win.EndMS, win.SeenMS, win.SurePct()
		row.window = m.windowOf(a, bucket, win)
	}
	for _, b := range simBuckets() {
		if win := a.now[b]; b != bucket && win.Full && win.Running(clock(t)) {
			row.fullAsked[b] = m.windowOf(a, b, win)
			if b == "week" {
				row.FullWeekMS = win.EndMS
			} else {
				row.FullSessionMS = win.EndMS
			}
		}
	}
	row.FreeMS, row.ExpireMS = row.DueMS, row.DueMS+row.Grace().Milliseconds()
	m.stats.asked++
	m.note(row, t)
}

func (m *simulation) promise(session string, acct int, t int64) {
	a := m.accounts[acct]
	for _, bucket := range simBuckets() {
		win := a.now[bucket]
		if win.Pct < 85 || !win.Running(clock(t)) || win.EndMS > clock(t)+armHorizon.Milliseconds() {
			continue
		}
		row := &simRow{acct: acct, window: m.windowOf(a, bucket, win)}
		row.SessionUUID, row.Bucket, row.AccountID, row.ArmedMS, row.Reason = session, bucket, int64(acct+1), clock(t), "why"
		row.DueMS, row.SinceMS, row.PeakPct = win.EndMS, win.SeenMS, win.Pct
		row.misled = row.window >= 0 && float64(win.Pct)-a.windows[bucket][row.window].raw(t) > 15
		row.FreeMS, row.ExpireMS = row.DueMS, row.DueMS+row.Grace().Milliseconds()
		m.stats.promised++
		m.note(row, t)
	}
}

// windowOf is the true window behind what is known.
func (m *simulation) windowOf(a *simAccount, bucket string, win store.Window) int {
	for _, e := range a.seen[bucket] {
		if e.SeenMS == win.SeenMS {
			return e.window
		}
	}
	return -1
}

func (m *simulation) pass(t int64, low map[string]bool, away func(string) bool) {
	var all []standing
	byID := map[int64]*simRow{}
	for _, w := range m.rows {
		a := m.accounts[w.acct]
		opened := reopened(&w.SessionWakeup, a.now[w.Bucket], clock(t))
		l := limits{session: a.now["session"], week: a.now["week"], extraUsage: a.extra, lowPriority: low[w.SessionUUID]}
		st := stand(w.SessionWakeup, opened, l, time.UnixMilli(clock(t)))
		w.SessionWakeup = st.SessionWakeup
		all = append(all, st)
		byID[w.ID] = w
	}
	carried := carriedBy(all)
	for _, st := range all {
		w := byID[st.ID]
		switch {
		case st.opened == "":
			continue
		case st.stale:
			m.stats.expired++
			// A few minutes can be missing here at the beginning of each hold.
			if w.could*minute < w.Grace().Milliseconds()-30*minute {
				m.failf(t, w, "expired, but it could go out only for %d minutes", w.could)
			}
		case carried[w.ID] != "":
			m.stats.carried++
			if !slices.ContainsFunc(all, func(o standing) bool { return o.ID != w.ID && o.SessionUUID == w.SessionUUID && o.Promised() }) {
				m.failf(t, w, "given up for another promise, and there is none")
			}
		case st.held:
			m.stats.held++
			continue
		case away(w.SessionUUID):
			w.Attempts++
			continue
		default:
			m.checkSent(w, st.opened, t, low[w.SessionUUID])
		}
		m.rows = slices.DeleteFunc(m.rows, func(o *simRow) bool { return o == w })
	}
}

func (m *simulation) checkSent(w *simRow, opened string, t int64, low bool) {
	m.stats.sent++
	a := m.accounts[w.acct]
	if w.Bucket != store.BucketTime && w.window >= 0 {
		truth := a.windows[w.Bucket][w.window]
		switch over := t >= truth.closes; {
		case opened == shouldHave:
			m.stats.clock++
		case strings.HasPrefix(opened, "has room again"):
			m.stats.room++
			if !over && !w.misled && (truth.given == 0 || t < truth.given) {
				m.failf(t, w, "%q, and nothing was given back", opened)
			}
		default:
			m.stats.reopened++
			if !over {
				m.failf(t, w, "%q, and it closes at %d", opened, truth.closes)
			}
		}
	}
	for _, b := range simBuckets() {
		i := a.shut(b, t)
		if i < 0 || a.extra || low && b == "session" {
			continue
		}
		if was, ok := w.fullAsked[b]; w.Asked() && ok && was == i {
			continue
		}
		m.failf(t, w, "sent into a %s window that is shown to be full", b)
	}
}

// watch counts for how long each wakeup could have gone out.
func (m *simulation) watch(t, step int64, passing bool, low map[string]bool, away func(string) bool) {
	for _, w := range m.rows {
		a := m.accounts[w.acct]
		if !a.open(w, t) {
			w.first, w.allowed = -1, 0
			continue
		}
		held := false
		for _, b := range simBuckets() {
			i := a.shut(b, t)
			was, ok := w.fullAsked[b]
			held = held || i >= 0 && !a.extra && !(low[w.SessionUUID] && b == "session") && !(w.Asked() && ok && was == i)
		}
		if held { // it can have been able to go out before
			if w.allowed = 0; w.Attempts == 0 {
				w.could = 0
			}
			continue
		}
		if w.first < 0 {
			w.first = t
		}
		if w.could += step; passing && w.could*minute > w.Grace().Milliseconds()+10*minute {
			if w.over += step; w.over > 10 {
				m.failf(t, w, "waits on after it could go out for %d minutes", w.could)
			}
		}
		if !passing || away(w.SessionUUID) {
			w.allowed = 0
			continue
		}
		if w.allowed += step; w.allowed > 10 {
			m.failf(t, w, "not sent although it could go out for %d minutes", w.allowed)
		}
	}
}

func simulate(seed uint64) *simulation {
	r := rand.New(rand.NewPCG(seed, 1))
	m := &simulation{r: r}
	var dark [][2]int64
	for range 2 {
		a := &simAccount{windows: map[string][]trueWindow{}, seen: map[string][]seen{}, late: map[string][]seen{}, now: map[string]store.Window{}, extra: chance(r, 0.1)}
		for _, b := range simBuckets() {
			var d [][2]int64
			a.windows[b], d = trueWindows(r, b)
			dark = append(dark, d...)
		}
		m.accounts = append(m.accounts, a)
	}
	outages, off := spans(r, 4, 600), spans(r, 3, 900)
	if chance(r, 0.2) { // a machine that is off for days
		from := r.Int64N(simAsking)
		off = append(off, [2]int64{from, from + 1440 + r.Int64N(4000)})
	}
	sessions := []string{"a", "b", "c"}
	gone, low := map[string][][2]int64{}, map[string]bool{}
	for _, s := range sessions {
		gone[s], low[s] = spans(r, 3, 400), chance(r, 0.15)
		if chance(r, 0.15) { // closed for good
			gone[s] = append(gone[s], [2]int64{r.Int64N(simAsking), simTail})
		}
	}
	step := int64(1)
	for t := int64(0); t < simTail && m.fault == ""; t += step {
		if t >= simAsking && t%5 == 0 {
			step = 5 // nothing new is asked for, and this takes most of the time
			if len(m.rows) == 0 {
				break
			}
		}
		on := !within(off, t)
		away := func(s string) bool { return within(gone[s], t) }
		for _, a := range m.accounts {
			m.observe(a, t, on, on && t%5 == 0 && !within(outages, t) && !within(dark, t))
		}
		if on && t < simAsking {
			for i, s := range sessions {
				switch acct := i % 2; {
				case away(s):
				case chance(r, 0.004):
					m.ask(s, acct, t)
				case chance(r, 0.002):
					m.promise(s, acct, t)
				case chance(r, 0.0002):
					m.rows = slices.DeleteFunc(m.rows, func(w *simRow) bool { return w.SessionUUID == s })
				}
			}
		}
		m.watch(t, step, on, low, away)
		if on {
			m.pass(t, low, away)
		}
		if t > simLength && len(m.rows) > 0 {
			m.failf(t, m.rows[0], "still pending")
		}
	}
	return m
}

func TestSimulatedTimelines(t *testing.T) {
	timelines := uint64(2000)
	if testing.Short() {
		timelines = 300
	}
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		total simStats
		bad   int
	)
	defer debug.SetGCPercent(debug.SetGCPercent(1000)) // much is made and nothing kept
	const workers = 3
	for n := range uint64(workers) {
		wg.Go(func() {
			for seed := n; seed < timelines; seed += workers {
				m := simulate(seed)
				mu.Lock()
				total.add(m.stats)
				if m.fault != "" {
					if bad++; bad <= 10 {
						t.Errorf("timeline %d, %s", seed, m.fault)
					}
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	t.Logf("%+v, %d with a fault", total, bad)
	if total.reopened == 0 || total.clock == 0 || total.room == 0 || total.held == 0 || total.carried == 0 || total.expired == 0 {
		t.Error("something never happened, so this tests less than it says")
	}
}
