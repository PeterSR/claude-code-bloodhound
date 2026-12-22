package announce

import (
	"context"
	"fmt"
	"time"

	ccsock "github.com/PeterSR/claude-code-socket-transport"

	"github.com/PeterSR/claude-code-bloodhound/internal/store"
)

func armAt(ctx context.Context, s *store.Store, sess ccsock.Session, now time.Time, plan armPlan) error {
	return arm(ctx, s, sess, 1, now, plan)
}

func askInDatabase(d *databaseTimeline, t int64) {
	if !chance(d.r, 0.03) {
		return
	}
	bucket := []string{"session", "week", store.BucketTime}[d.r.IntN(3)]
	w := store.SessionWakeup{SessionUUID: d.sess.SessionID, Bucket: bucket, AccountID: 1, AskedMS: clock(t), AskNote: fmt.Sprint(bucket, t)}
	w.DueMS = clock(t + 10 + d.r.Int64N(300))
	for _, b := range []string{"session", "week"} {
		win, err := d.s.WindowNow(d.t.Context(), 1, b, clock(t))
		if err != nil {
			d.t.Fatal(err)
		}
		switch {
		case b == bucket && !win.Running(clock(t)):
			return
		case b == bucket:
			w.DueMS, w.SinceMS, w.PeakPct = win.EndMS, win.SeenMS, win.SurePct()
		case b == "session" && win.Full && win.Running(clock(t)):
			w.FullSessionMS = win.EndMS
		case win.Full && win.Running(clock(t)):
			w.FullWeekMS = win.EndMS
		}
	}
	w.ExpireMS = w.DueMS + w.Grace().Milliseconds()
	if _, err := d.s.RequestWakeup(d.t.Context(), w); err != nil && err != store.ErrTooOften && err != store.ErrTooManyWakeups {
		d.t.Fatal(err)
	}
}
