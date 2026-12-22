package announce

import (
	"fmt"
	"time"

	"github.com/PeterSR/claude-code-bloodhound/internal/budget"
	"github.com/PeterSR/claude-code-bloodhound/internal/store"
	"github.com/PeterSR/claude-code-bloodhound/internal/whenfmt"
)

// When a wakeup goes out. Two questions, asked anew in every pass and answered
// from the newest evidence alone: has the window it waits for reopened, and can
// the session work now. Everything here is a function of what it is given.

const (
	hasReopened  = "has reopened"
	shouldHave   = "should have reopened by now"
	hasRoomAgain = "has room again: it was read at %d%%"
	gotUsageBack = 1000 // a PeakPct that no reading comes near again
)

// reopened says how the window that w waits for has reopened, in the words for
// the session, or "" when it has not. win is that window now. What it shows of
// the window still waited for is written into w.
func reopened(w *store.SessionWakeup, win store.Window, nowMS int64) string {
	if w.Bucket != store.BucketTime && win.SeenMS > w.SinceMS {
		// A reading from after the end that still shows the old window proves nothing.
		if win.EndMS == 0 || !win.Same(w.Bucket, w.DueMS, w.SinceMS) {
			return hasReopened
		}
		w.DueMS, w.SinceMS = win.EndMS, win.SeenMS
		if win.PrevPct >= 0 {
			w.PeakPct = max(w.PeakPct, win.SurePct())
			if w.PeakPct-max(win.Pct, win.PrevPct) >= store.GivenBack {
				w.PeakPct = gotUsageBack
			}
		}
	}
	switch {
	case w.DueMS <= nowMS:
		return shouldHave
	case w.PeakPct == gotUsageBack:
		return fmt.Sprintf(hasRoomAgain, win.Pct)
	}
	return ""
}

// limits is what a pass knows of the account a session runs on.
type limits struct {
	session, week store.Window
	// extraUsage carries every request, lowPriority those of this session
	// through the 5h window.
	extraUsage, lowPriority bool
}

// holds returns the window that would refuse the turn a wakeup starts, and until
// when. until is 0 when there is none.
func (l limits) holds(w store.SessionWakeup, nowMS int64) (bucket string, until int64) {
	if l.extraUsage {
		return "", 0
	}
	for _, c := range []struct {
		bucket  string
		win     store.Window
		fullAsk int64
		carried bool
	}{
		{budget.BucketSession, l.session, w.FullSessionMS, l.lowPriority},
		{budget.BucketWeek, l.week, w.FullWeekMS, false},
	} {
		if !c.win.Full || !c.win.Running(nowMS) || c.carried || c.win.EndMS <= until {
			continue
		}
		// A session that asks can work, whatever is full at that moment.
		if w.Asked() && c.fullAsk > 0 && c.win.Same(c.bucket, c.fullAsk, w.AskedMS) {
			continue
		}
		bucket, until = c.bucket, c.win.EndMS
	}
	return bucket, until
}

// standing is where a pending wakeup stands in this pass.
type standing struct {
	store.SessionWakeup
	// opened is what to say of its window, "" while it is still waited for.
	opened string
	// held is set while the session could not work if it was woken.
	held bool
	// stale is set when it could have gone out too long ago.
	stale bool
}

// stand answers both questions for one wakeup.
//
// Its grace runs only while it can go out: from FreeMS, which follows what is
// known of that moment, so that it is right also when no pass runs for days and
// the evidence is gone by then. A hold stops it, and what is left counts on from
// the end of the hold. So a session that is gone for good still loses its wakeup.
func stand(w store.SessionWakeup, opened string, l limits, now time.Time) standing {
	nowMS := now.UnixMilli()
	left := w.ExpireMS - max(w.FreeMS, nowMS)
	st := standing{SessionWakeup: w, opened: opened}
	bucket, until := l.holds(w, nowMS)
	switch {
	case opened == "":
		left = w.Grace().Milliseconds()
		st.Attempts, st.FreeMS, st.Note = 0, max(w.DueMS, until), ""
	case until > 0:
		st.held = true
		st.FreeMS = until
		if w.Attempts == 0 { // no pass ran while it could go out
			left = w.Grace().Milliseconds()
		}
	default:
		st.FreeMS = min(w.FreeMS, nowMS)
	}
	if until > 0 && (st.held || until > w.DueMS) {
		st.Note = fmt.Sprintf("the %s window is full until %s", budget.BucketLabel(bucket), whenfmt.Clock(time.UnixMilli(until).In(now.Location()), now))
	}
	st.ExpireMS = max(st.FreeMS, nowMS) + left
	st.stale = opened != "" && !st.held && nowMS > st.ExpireMS
	return st
}

// carriedBy says which of the promises that came due give way to another one.
//
// A session warned about both windows must not be woken by the 5h reopening
// while the week is still shut: that hands it back the wall it stopped at, at the
// cost of the whole prefix. The later promise carries it instead. And both
// windows reopening in the same pass is one event to the session, not two: the
// later of them speaks, because it is the one that was holding the work up. A
// wakeup the session merely asked for says nothing about its window being shut,
// and is delivered as it was asked.
func carriedBy(all []standing) map[int64]string {
	type meterOf struct {
		session string
		account int64
	}
	shut, speaks := map[meterOf]int64{}, map[meterOf]int64{}
	for _, w := range all {
		of := meterOf{w.SessionUUID, w.AccountID}
		switch {
		case !w.Promised() || w.stale: // a stale promise never speaks
		case w.opened == "":
			shut[of] = max(shut[of], w.DueMS)
		default:
			speaks[of] = max(speaks[of], w.DueMS)
		}
	}
	out := map[int64]string{}
	for _, w := range all {
		of := meterOf{w.SessionUUID, w.AccountID}
		switch {
		case w.Asked() || w.stale || w.opened == "":
		case shut[of] > w.DueMS:
			out[w.ID] = "another window this session was warned about is still shut"
		case speaks[of] > w.DueMS:
			out[w.ID] = "a later window reopened in the same pass and carries this"
		}
	}
	return out
}
