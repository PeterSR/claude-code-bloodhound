package usage

import (
	"context"
	"errors"
	"testing"
	"time"
)

// testCadence is a Cadence on a hand-driven clock with no jitter.
func testCadence(pollInterval time.Duration) (*Cadence, *time.Time) {
	now := time.Date(2026, 1, 2, 6, 0, 0, 0, time.UTC)
	c := NewCadence(pollInterval)
	c.now = func() time.Time { return now }
	c.rand = func() float64 { return 0.5 }
	return c, &now
}

func reading(session, week int) Result {
	return Result{Source: SourceAPI, OK: true, SessionPct: &session, WeekPct: &week}
}

// apiIn is how far the api's next planned slot is from now.
func apiIn(c *Cadence, dir string) time.Duration {
	st := c.dirs[dir]
	return st.apiAt().Sub(c.now())
}

func TestCadence_RateLimitBacksOffThenRecovers(t *testing.T) {
	c, now := testCadence(5 * time.Minute)

	f := &fakeSources{apiErr: &APIError{Status: 429}}
	if _, fb, _ := Collect(context.Background(), f.opts(ModeAuto, c)); fb == nil {
		t.Fatal("429 did not fall back")
	}

	// Inside the backoff the api is not asked at all.
	*now = now.Add(edgeBackoff - time.Minute)
	f.apiErr = nil
	_, fb, _ := Collect(context.Background(), f.opts(ModeAuto, c))
	if !errors.Is(fb, ErrAPIBackoff) || f.apiCalls != 1 {
		t.Fatalf("backoff not honoured: fallback=%v apiCalls=%d", fb, f.apiCalls)
	}
	// The cadence is per dir.
	other := f.opts(ModeAuto, c)
	other.API.ConfigDir = "/cfg/b"
	if res, _, _ := Collect(context.Background(), other); res.Source != SourceAPI {
		t.Error("a 429 on one dir blocked another")
	}

	// After it, the api is back.
	*now = now.Add(2 * time.Minute)
	if res, fb, _ := Collect(context.Background(), f.opts(ModeAuto, c)); res.Source != SourceAPI || fb != nil {
		t.Fatalf("api not retried after backoff: source=%q fallback=%v", res.Source, fb)
	}
}

func TestRateLimitWait(t *testing.T) {
	for _, tc := range []struct {
		strikes    int
		retryAfter time.Duration
		want       time.Duration
	}{
		{1, 0, edgeBackoff},                              // saturated edge: five minutes
		{5, 0, 480 * time.Second},                        // the curve outgrows the edge wait
		{9, 0, backoffCap},                               // and is capped
		{1, 2 * time.Minute, 2 * time.Minute},            // a short ask is honoured as is
		{5, 2 * time.Minute, 480 * time.Second},          // unless the curve is already longer
		{1, time.Hour, time.Hour + retryAfterMargin},     // a long ask gets the margin
		{1, 3 * time.Hour, time.Hour + retryAfterMargin}, // but never parks the api past one hour and the margin
	} {
		if got := rateLimitWait(tc.strikes, tc.retryAfter); got != tc.want {
			t.Errorf("rateLimitWait(%d, %s) = %s, want %s", tc.strikes, tc.retryAfter, got, tc.want)
		}
	}
}

func TestCadence_OtherErrorsDoNotBackOff(t *testing.T) {
	c, _ := testCadence(5 * time.Minute)
	for _, err := range []error{ErrTokenExpired, &APIError{Status: 401}, &APIError{Status: 503}} {
		c.noteAPI("/d", Result{}, err)
		if _, reason := c.apiBlocked("/d"); errors.Is(reason, ErrAPIBackoff) {
			t.Errorf("%v set a rate-limit backoff", err)
		}
		if got := apiIn(c, "/d"); got != 5*time.Minute {
			t.Errorf("%v: next api in %s, want the normal cadence", err, got)
		}
	}
}

func TestCadence_Plan(t *testing.T) {
	c, now := testCadence(5 * time.Minute)
	step := func(session, week int, want time.Duration) {
		t.Helper()
		*now = c.dirs["/d"].apiAt()
		c.noteAPI("/d", reading(session, week), nil)
		if got := apiIn(c, "/d"); got != want {
			t.Errorf("after %d%%/%d%%: next api in %s, want %s", session, week, got, want)
		}
	}
	c.noteAPI("/d", reading(10, 20), nil) // first reading: nothing to compare
	if got := apiIn(c, "/d"); got != MinAPIInterval {
		t.Fatalf("first plan %s, want %s", got, MinAPIInterval)
	}
	step(10, 20, 270*time.Second) // still: stretch x1.5
	step(10, 20, 5*time.Minute)   // up to the poll interval
	step(10, 20, 5*time.Minute)
	step(10, 24, MinAPIInterval)    // moving: halve, floored at three minutes
	step(80, 86, UrgentAPIInterval) // moving within 15 points of full
	step(80, 90, UrgentAPIInterval)
	step(80, 90, MinAPIInterval) // stopped: straight back to the floor, not 90s
}

func TestCadence_RecentRateLimitStretchesAndSuppressesUrgent(t *testing.T) {
	c, now := testCadence(5 * time.Minute)
	c.noteAPI("/d", reading(80, 80), nil)
	*now = now.Add(time.Minute)
	c.noteAPI("/d", Result{}, &APIError{Status: 429})

	want := []time.Duration{post429MinInterval, 540 * time.Second, 810 * time.Second, 1215 * time.Second, post429MaxInterval}
	pct := 80
	for i, w := range want {
		*now = c.dirs["/d"].apiAt()
		pct += 2 // moving near the limit, which would be urgent without the 429
		c.noteAPI("/d", reading(pct, pct), nil)
		if got := c.dirs["/d"].interval; got != w {
			t.Errorf("success %d after the 429: interval %s, want %s", i+1, got, w)
		}
	}

	// The next slot is more than an hour after the 429, and the stretch is
	// gone: a still meter goes straight back to the ceiling...
	*now = c.dirs["/d"].apiAt()
	if now.Sub(c.dirs["/d"].last429) < recent429Window {
		t.Fatal("test setup: still inside the 429 window")
	}
	c.noteAPI("/d", reading(pct, pct), nil)
	if got := c.dirs["/d"].interval; got != 5*time.Minute {
		t.Errorf("after the 429 window, still: interval %s, want the ceiling", got)
	}
	// ...and a moving one near the limit is urgent again.
	*now = c.dirs["/d"].apiAt()
	c.noteAPI("/d", reading(pct+2, pct+2), nil)
	if got := c.dirs["/d"].interval; got != UrgentAPIInterval {
		t.Errorf("after the 429 window, climbing: interval %s, want urgent", got)
	}
}

func TestCadence_NextPollNeverPassesAReset(t *testing.T) {
	c, now := testCadence(5 * time.Minute)
	res := reading(50, 50)
	reset := now.Add(time.Minute)
	res.SessionResetAt = &reset
	c.noteAPI("/d", res, nil)
	if got, want := apiIn(c, "/d"), time.Minute+resetSlack; got != want {
		t.Errorf("next api in %s, want %s (the reset plus slack)", got, want)
	}
}

func TestCadence_Due(t *testing.T) {
	t.Run("a new dir is due", func(t *testing.T) {
		c, _ := testCadence(5 * time.Minute)
		for _, m := range []string{ModeAuto, ModeAPI, ModePTY} {
			if !c.Due("/d", m) {
				t.Errorf("%s: new dir not due", m)
			}
		}
		var nilCadence *Cadence
		if !nilCadence.Due("/d", ModeAuto) {
			t.Error("nil cadence not due")
		}
	})

	t.Run("auto waits for a jittered api slot instead of filling in", func(t *testing.T) {
		c, now := testCadence(5 * time.Minute)
		c.rand = func() float64 { return 1 } // the latest jitter: +10%
		c.noteAPI("/d", reading(10, 10), nil)
		*now = now.Add(time.Second)
		c.noteAPI("/d", reading(10, 10), nil)
		*now = c.dirs["/d"].apiAt()
		c.noteAPI("/d", reading(10, 10), nil) // plans 300s + 10%
		*now = now.Add(5 * time.Minute)
		if c.Due("/d", ModeAuto) {
			t.Error("pty filled in ahead of an api slot inside its jitter")
		}
		*now = now.Add(30 * time.Second)
		if !c.Due("/d", ModeAuto) {
			t.Error("api slot reached but not due")
		}
	})

	t.Run("auto fills in with the pty while the api is stretched", func(t *testing.T) {
		c, now := testCadence(5 * time.Minute)
		c.noteAPI("/d", Result{}, &APIError{Status: 429})
		*now = c.dirs["/d"].apiAt()
		c.noteAPI("/d", reading(10, 10), nil) // plans 360s after a recent 429
		*now = now.Add(5 * time.Minute)
		if !c.Due("/d", ModeAuto) {
			t.Fatal("no pty fill-in while the api is stretched past the poll interval")
		}
		if _, reason := c.apiBlocked("/d"); !errors.Is(reason, ErrAPINotDue) {
			t.Errorf("fill-in reason %v, want ErrAPINotDue", reason)
		}
		if c.Due("/d", ModeAPI) {
			t.Error("api mode due before the api's slot")
		}
	})

	t.Run("a short poll interval fills in between api polls", func(t *testing.T) {
		c, now := testCadence(time.Minute)
		c.noteAPI("/d", reading(10, 10), nil)
		*now = now.Add(time.Minute)
		if !c.Due("/d", ModeAuto) {
			t.Error("a one-minute poll interval did not fill in")
		}
		if c.Due("/d", ModeAPI) {
			t.Error("api mode went faster than its floor")
		}
	})

	t.Run("pty mode keeps the poll interval", func(t *testing.T) {
		c, now := testCadence(5 * time.Minute)
		c.notePTY("/d", Result{}, nil)
		*now = now.Add(5*time.Minute - time.Second)
		if c.Due("/d", ModePTY) {
			t.Error("due early")
		}
		*now = now.Add(time.Second)
		if !c.Due("/d", ModePTY) {
			t.Error("not due at the poll interval")
		}
	})

	t.Run("a deferred dir waits out the poll interval", func(t *testing.T) {
		c, now := testCadence(5 * time.Minute)
		c.Defer("/d")
		*now = now.Add(15 * time.Second)
		if c.Due("/d", ModeAuto) {
			t.Error("deferred dir due on the next tick")
		}
	})
}
