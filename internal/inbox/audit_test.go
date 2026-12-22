//go:build !windows

package inbox

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/PeterSR/claude-code-bloodhound/internal/store"
)

// The reproductions of the second audit that are about when a wakeup goes out.
// Those of the first are in delivery_test.go, those about durations in
// duration_test.go.

func (m *machine) window(at time.Time, bucket string, pct int, end time.Time) {
	m.t.Helper()
	if bucket == "week" {
		m.both("work", at, 40, at.Add(3*time.Hour), pct, end)
	} else {
		m.both("work", at, pct, end, 30, at.Add(72*time.Hour))
	}
}

func (c *client) nothingYet(what string) {
	c.m.t.Helper()
	select {
	case got := <-c.received:
		c.m.t.Errorf("%s: %s", what, got)
	case <-time.After(50 * time.Millisecond):
	}
}

func asking(bucket string) string {
	if bucket == "week" {
		return "wake me on week reset: go on"
	}
	return "wake me on reset: go on"
}

// MF-1: a drop in the percentage, or the reset of the window before, is not a
// reset of the window that the same reading still shows.
func TestADropInAWindowThatGoesOnIsNoReset(t *testing.T) {
	for _, bucket := range []string{"session", "week"} {
		for _, c := range []struct {
			name     string
			readings []int
		}{
			{"three points", []int{77, 81}},
			{"one misread", []int{4, 80}},
			{"slowly, by a few points", []int{77, 74, 71, 69}},
		} {
			m := newMachine(t, "work")
			now := time.Now().Truncate(time.Second)
			end := now.Add(3 * time.Hour)
			m.window(now.Add(-time.Minute), bucket, 80, end)
			sess := m.session("work", "session-abc12345")
			has(t, first(m.at(now, asking(bucket))), "Noted")
			for i, pct := range c.readings {
				at := now.Add(time.Duration(5*i+4) * time.Minute)
				m.window(at, bucket, pct, end)
				if st := m.run(at.Add(time.Minute)); st.Resumed != 0 {
					t.Errorf("%s, %s: woken at %d%%", bucket, c.name, pct)
				}
			}
			sess.nothingYet(c.name)
			if st := m.run(end.Add(time.Minute)); st.Resumed != 1 {
				t.Errorf("%s, %s: not woken at the end: %v", bucket, c.name, st.Skipped)
				continue
			}
			has(t, sess.next(), "should have reopened by now", "go on")
		}
	}
}

func first(reply string, _ bool) string { return reply }

func TestTheResetOfTheWindowBeforeIsNotTheOneWaitedFor(t *testing.T) {
	m := newMachine(t, "work")
	now := time.Now().Truncate(time.Second)
	c := m.session("work", "session-abc12345")
	m.reading("work", now.Add(-4*time.Hour), 50, now.Add(-3*time.Hour)) // polls fail afterwards
	end := now.Add(2 * time.Hour)
	m.refusal("work", "session", now.Add(-10*time.Minute), end)
	if _, err := m.s.DB.Exec(`INSERT INTO quota_signals (session_uuid, ts_unix_ms, kind, account_id) VALUES (?, ?, 'low_priority_on', ?)`,
		c.id, now.Add(-9*time.Minute).UnixMilli(), m.accountID("work")); err != nil {
		t.Fatal(err)
	}
	has(t, first(m.at(now, "wake me on reset: go on")), "Noted", end.Format("15:04 MST"))
	m.reading("work", now.Add(4*time.Minute), 100, end)
	if m.run(now.Add(5*time.Minute)).Resumed != 0 {
		t.Error("woken at 100%")
	}
	if m.run(end.Add(time.Minute)).Resumed != 1 {
		t.Error("not woken at the end")
	}
	has(t, c.next(), "go on")
}

func TestARealEarlyResetWakesAtOnce(t *testing.T) {
	for bucket, length := range map[string]time.Duration{"session": 5 * time.Hour, "week": 7 * 24 * time.Hour} {
		m := newMachine(t, "work")
		now := time.Now().Truncate(time.Second)
		m.window(now.Add(-time.Minute), bucket, 80, now.Add(3*time.Hour))
		c := m.session("work", "session-abc12345")
		has(t, first(m.at(now, asking(bucket))), "Noted")
		m.window(now.Add(10*time.Minute), bucket, 1, now.Add(8*time.Minute+length))
		if m.run(now.Add(11*time.Minute)).Resumed != 1 {
			t.Fatalf("%s: not woken", bucket)
		}
		has(t, c.next(), "has reopened")
	}
}

// The window was reset just before the request, and the reading that shows it
// comes just after.
func TestAResetNobodyHadReadWhenItWasAsked(t *testing.T) {
	m := newMachine(t, "work")
	now := time.Now().Truncate(time.Second)
	m.reading("work", now.Add(-3*time.Minute), 80, now.Add(2*time.Hour))
	c := m.session("work", "session-abc12345")
	has(t, first(m.at(now, "wake me on reset")), "Noted")
	m.reading("work", now.Add(2*time.Minute), 1, now.Add(5*time.Hour-time.Minute))
	if m.run(now.Add(3*time.Minute)).Resumed != 1 {
		t.Fatal("not woken")
	}
	has(t, c.next(), "has reopened")
}

// The provider gave usage back and left the end of the window where it was.
func TestAWindowWithRoomAgainEndsTheWait(t *testing.T) {
	for _, bucket := range []string{"session", "week"} {
		for _, kind := range []string{"request", "promise"} {
			m := newMachine(t, "work")
			now := time.Now().Truncate(time.Second)
			end := now.Add(4 * time.Hour)
			m.window(now.Add(-6*time.Minute), bucket, 100, end)
			m.window(now.Add(-time.Minute), bucket, 100, end)
			c := m.session("work", "session-abc12345")
			if kind == "request" {
				has(t, first(m.at(now, asking(bucket))), "Noted")
			} else if _, err := m.s.ArmWakeup(context.Background(), store.SessionWakeup{SessionUUID: c.id, PID: c.pid, Bucket: bucket, AccountID: m.accountID("work"),
				PeakPct: 100, ArmedMS: now.UnixMilli(), DueMS: end.UnixMilli(), ExpireMS: end.Add(store.PromiseGrace).UnixMilli()}); err != nil {
				t.Fatal(err)
			}
			m.window(now.Add(4*time.Minute), bucket, 3, end)
			if m.run(now.Add(5*time.Minute)).Resumed != 0 {
				t.Errorf("%s, %s: woken by one reading", bucket, kind)
			}
			m.window(now.Add(9*time.Minute), bucket, 3, end)
			if st := m.run(now.Add(10 * time.Minute)); st.Resumed != 1 {
				t.Errorf("%s, %s: not woken: %v", bucket, kind, st.Skipped)
				continue
			}
			has(t, c.next(), "has room again: it was read at 3%")
		}
	}
}

// MF-2: a refusal holds only while it is the newest evidence for its window.
func TestARefusalThatNewerReadingsContradictHoldsNothing(t *testing.T) {
	for _, bucket := range []string{"", "week", "session"} {
		for _, kind := range []string{"request", "promise"} {
			name := fmt.Sprintf("%s, bucket %q", kind, bucket)
			m := newMachine(t, "work")
			now := time.Now().Truncate(time.Second)
			end := now.Add(3 * time.Hour)
			due := now.Add(31 * time.Minute)
			m.reading("work", now.Add(-time.Minute), 40, end)
			c := m.session("work", "session-abc12345")
			if kind == "request" {
				has(t, first(m.at(now, "wake me in 30m: check the build")), "Noted")
			} else {
				due = end.Add(2 * time.Minute)
				if _, err := m.s.ArmWakeup(context.Background(), store.SessionWakeup{SessionUUID: c.id, PID: c.pid, Bucket: "session", AccountID: m.accountID("work"),
					ArmedMS: now.UnixMilli(), DueMS: end.UnixMilli(), ExpireMS: end.Add(store.PromiseGrace).UnixMilli()}); err != nil {
					t.Fatal(err)
				}
			}
			until := now.Add(5 * 24 * time.Hour)
			if bucket == "session" {
				until = end
			}
			m.refusal("work", bucket, now.Add(5*time.Minute), until)
			if kind == "promise" {
				m.reading("work", end.Add(time.Minute), 3, end.Add(5*time.Hour))
			} else {
				m.reading("work", now.Add(20*time.Minute), 45, end)
			}
			if st := m.run(due); st.Resumed != 1 {
				t.Errorf("%s: %v", name, st.Skipped)
				continue
			}
			c.next()
		}
	}
}

// MF-3: what the reply says will not hold the wakeup never does, however often it
// is seen again.
func TestWhatTheReplySaysDoesNotHoldIt(t *testing.T) {
	for _, bucket := range []string{"", "week", "session"} {
		for _, newest := range []string{"refusal", "reading"} {
			name := fmt.Sprintf("bucket %q, the %s is newer", bucket, newest)
			m := newMachine(t, "work")
			now := time.Now().Truncate(time.Second)
			readAt := now.Add(-time.Minute)
			if newest == "refusal" {
				readAt = now.Add(-10 * time.Minute)
			}
			m.reading("work", readAt, 40, now.Add(3*time.Hour))
			until := now.Add(50 * time.Hour)
			if bucket == "session" {
				until = now.Add(3 * time.Hour)
			}
			m.refusal("work", bucket, now.Add(-5*time.Minute), until)
			c := m.session("work", "session-abc12345")
			reply, _ := m.at(now, "wake me in 30m: check the build")
			says := strings.Contains(reply, "This wakeup does not wait for that.")
			if says != (bucket != "" && newest == "refusal") {
				t.Errorf("%s: %s", name, reply)
			}
			m.refusal("work", bucket, now.Add(10*time.Minute), until)
			// It is held only by what became full after it was noted.
			held := bucket != "" && !says
			if st := m.run(now.Add(31 * time.Minute)); (st.Resumed == 0) != held {
				t.Errorf("%s: resumed %d, %v", name, st.Resumed, st.Skipped)
			}
			if held {
				if st := m.run(until.Add(time.Minute)); st.Resumed != 1 {
					t.Errorf("%s: not woken after it: %v", name, st.Skipped)
				}
			}
			has(t, c.next(), "check the build")
		}
	}
}

// L-2: an end that is further off than the window is long.
func TestAnEndTooFarOffIsNotWaitedFor(t *testing.T) {
	m := newMachine(t, "work")
	now := time.Now().Truncate(time.Second)
	m.reading("work", now.Add(-time.Minute), 97, now.Add(24*time.Hour-time.Minute))
	reply, ok := m.at(now, "wake me on reset")
	if ok || len(m.pending()) != 0 {
		t.Errorf("noted: %s", reply)
	}
	has(t, reply, "Not noted", "not known when it resets")
	// The reading before it still counts.
	m.reading("work", now.Add(-10*time.Minute), 96, now.Add(time.Hour))
	has(t, first(m.at(now, "wake me on reset")), "Noted", "in 1h")
}

// L-4: the machine was off from before the due moment until after the hold, and
// the first reading afterwards shows nothing of the hold any more.
func TestAHoldThatPassedWhileTheMachineWasOff(t *testing.T) {
	m := newMachine(t, "work")
	now := time.Now().Truncate(time.Second)
	m.reading("work", now.Add(-time.Minute), 40, now.Add(3*time.Hour))
	c := m.session("work", "session-abc12345")
	has(t, first(m.at(now, "wake me in 2h: go on")), "Noted")
	weekEnd := now.Add(70 * time.Hour)
	m.refusal("work", "week", now.Add(5*time.Minute), weekEnd)
	m.run(now.Add(6 * time.Minute))
	has(t, first(m.at(now.Add(7*time.Minute), "list")), "the week window is full until")
	back := weekEnd.Add(20 * time.Hour)
	m.both("work", back.Add(-time.Minute), 1, back.Add(4*time.Hour), 1, back.Add(148*time.Hour))
	if st := m.run(back); st.Resumed != 1 {
		t.Fatalf("not woken: %v", st.Skipped)
	}
	has(t, c.next(), "go on", "late")
}

// L-1: sessions cannot find an agent without its entry.
func TestAnAgentWhoseEntryWasDeletedComesBack(t *testing.T) {
	m := newMachine(t, "work", "private")
	m.tick("work", "private")
	c := m.session("private", "session-abc12345")
	c.nothingWaiting()
	a, ok := c.agent()
	if !ok {
		t.Fatal("not listed")
	}
	m.tick("work", "private")
	if b, _ := c.agent(); b.PID != a.PID {
		t.Error("started again without a reason")
	}
	if err := os.Remove(a.File); err != nil {
		t.Fatal(err)
	}
	eventually(t, "it to be listed again", func() bool {
		m.tick("work", "private")
		_, ok := c.agent()
		return ok
	})
	c.nothingWaiting()
}

// L-5: one sender after the other would wait for the slowest.
func TestAnswersGoOutSideBySideAndInOrder(t *testing.T) {
	var l lanes
	hold, slow := make(chan struct{}), make(chan struct{}, 10)
	for i := range atOnce + 1 {
		l.do(fmt.Sprint("slow", i), func() { slow <- struct{}{}; <-hold })
	}
	for range atOnce {
		<-slow
	}
	select {
	case <-slow:
		t.Errorf("more than %d at once", atOnce)
	case <-time.After(50 * time.Millisecond):
	}
	close(hold)
	l.running.Wait()

	hold = make(chan struct{})
	l.do("stopped", func() { <-hold })
	var order []int
	for i := range 50 {
		l.do("quick", func() { order = append(order, i) })
	}
	eventually(t, "the quick one", func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		_, busy := l.waiting["quick"]
		return !busy
	})
	close(hold)
	l.running.Wait()
	for i, n := range order {
		if n != i || len(order) != 50 {
			t.Fatalf("order = %v", order)
		}
	}
	if len(l.waiting) != 0 {
		t.Errorf("left: %v", l.waiting)
	}
}
