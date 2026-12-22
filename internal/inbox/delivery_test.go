//go:build !windows

package inbox

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	ccsock "github.com/PeterSR/claude-code-socket-transport"

	"github.com/PeterSR/claude-code-bloodhound/internal/announce"
	"github.com/PeterSR/claude-code-bloodhound/internal/store"
	"github.com/PeterSR/claude-code-bloodhound/internal/usage"
)

// listenerCommand makes the test binary a session that can be stopped: it writes
// everything it reads from a socket to a file.
const listenerCommand = "__test-listener"

func listen(sock, out string) error {
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, c); err != nil {
			return err
		}
		c.Close()
	}
}

func (m *machine) run(at time.Time) announce.Stats {
	m.t.Helper()
	st, err := announce.Run(context.Background(), m.s, announce.Options{Now: at})
	if err != nil {
		m.t.Fatal(err)
	}
	return st
}

func (m *machine) refusal(dir, bucket string, at, until time.Time) {
	m.t.Helper()
	if _, err := m.s.DB.Exec(`INSERT INTO quota_signals (session_uuid, ts_unix_ms, kind, bucket, reset_ts_unix_ms, account_id)
		VALUES ('x', ?, 'rate_limited', ?, ?, ?)`, at.UnixMilli(), bucket, until.UnixMilli(), m.accountID(dir)); err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) both(dir string, at time.Time, pct int, reset time.Time, week int, weekReset time.Time) {
	m.t.Helper()
	if _, err := m.s.RecordUsage(context.Background(), m.accountID(dir), usage.Result{OK: true, Source: usage.SourceAPI, FetchedAt: at,
		SessionPct: &pct, SessionResetAt: &reset, WeekPct: &week, WeekResetAt: &weekReset}, nil); err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) pending() []store.SessionWakeup {
	m.t.Helper()
	p, err := m.s.PendingWakeups(context.Background())
	if err != nil {
		m.t.Fatal(err)
	}
	return p
}

// A process that is stopped, as Ctrl-Z does, still has a socket that takes
// messages. It reads them when it goes on.
func TestAStoppedSessionGetsItsWakeupOnce(t *testing.T) {
	m := newMachine(t, "work")
	now := time.Now()
	sock, out := filepath.Join(m.home, "z.sock"), filepath.Join(m.home, "got")
	proc := exec.Command(os.Args[0], listenerCommand, sock, out)
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proc.Process.Kill(); _ = proc.Wait() })
	eventually(t, "the listener", func() bool { return ccsock.Probe(sock, time.Second) })
	pid := proc.Process.Pid
	tok, err := ccsock.ProcessStartToken(pid)
	if err != nil {
		t.Fatal(err)
	}
	m.entry(filepath.Join(m.dir("work"), "sessions", strconv.Itoa(pid)+".json"),
		map[string]any{"pid": pid, "sessionId": "session-abc12345", "messagingSocketPath": sock, "procStart": tok, "cwd": "/x"})
	if r, ok := m.at(now, "wake me in 1m: go on"); !ok {
		t.Fatal(r)
	}
	if err := proc.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		m.run(now.Add(time.Duration(i+3) * time.Minute))
	}
	if err := proc.Process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	copies := func() (n int) {
		f, err := os.Open(out)
		if err != nil {
			return 0
		}
		defer f.Close()
		for sc := bufio.NewScanner(f); sc.Scan(); {
			var frame struct{ Type string }
			if json.Unmarshal(sc.Bytes(), &frame) == nil && frame.Type == "user" {
				n++
			}
		}
		return n
	}
	eventually(t, "it to read the wakeup", func() bool { return copies() > 0 })
	time.Sleep(300 * time.Millisecond)
	if n := copies(); n != 1 {
		t.Errorf("%d copies", n)
	}
	if p := m.pending(); len(p) != 0 {
		t.Errorf("still pending: %+v", p)
	}
	rows, _ := m.s.RecentWakeups(context.Background(), 1)
	if len(rows) != 1 || rows[0].Outcome != "unconfirmed" || !strings.Contains(rows[0].Note, "timeout") {
		t.Errorf("row = %+v", rows)
	}
}

// The daemon's pass and one that somebody runs by hand.
func TestTwoPassesAtOnceSendOneMessage(t *testing.T) {
	m := newMachine(t, "work")
	now := time.Now()
	m.tick("work")
	c := m.session("work", "session-abc12345")
	for i := range 5 {
		if r, ok := m.at(now, "wake me in "+strconv.Itoa(20*i+1)+"m"); !ok {
			t.Fatal(r)
		}
		done := make(chan int, 4)
		for range cap(done) {
			go func() {
				s, err := store.Open(context.Background())
				if err != nil {
					t.Error(err)
					done <- 0
					return
				}
				defer s.Close()
				st, _ := announce.Run(context.Background(), s, announce.Options{Now: now.Add(time.Duration(20*i+3) * time.Minute)})
				done <- st.Resumed
			}()
		}
		resumed := 0
		for range cap(done) {
			resumed += <-done
		}
		c.next()
		time.Sleep(50 * time.Millisecond)
		if n := len(c.received); n != 0 || resumed != 1 {
			t.Fatalf("round %d: %d messages too many, resumed %d", i, n, resumed)
		}
	}
}

// Extra usage was turned on, or a bigger plan bought: the session works, or it
// could not have asked.
func TestARefusalFromBeforeTheRequestDoesNotHoldIt(t *testing.T) {
	for _, bucket := range []string{"week", ""} {
		m := newMachine(t, "work")
		now := time.Now()
		m.tick("work")
		c := m.session("work", "session-abc12345")
		m.reading("work", now.Add(-2*time.Hour), 42, now.Add(time.Hour))
		m.refusal("work", bucket, now.Add(-time.Hour), now.Add(70*time.Hour))
		got := c.ask("wake me in 2h: look at the deploy")
		if says := strings.Contains(got, "The week window is full until") && strings.Contains(got, "This wakeup does not wait for that."); says != (bucket == "week") {
			t.Errorf("bucket %q: %s", bucket, got)
		}
		if st := m.run(now.Add(3 * time.Hour)); st.Resumed != 1 {
			t.Errorf("bucket %q: %v", bucket, st.Skipped)
			continue
		}
		has(t, c.next(), "look at the deploy")
	}
}

// Also when it is the window waited for, and nothing but the clock says that it
// reopened.
func TestARefusalAfterTheRequestHoldsIt(t *testing.T) {
	for _, bucket := range []string{"session", "week"} {
		m := newMachine(t, "work")
		now := time.Now()
		m.tick("work")
		c := m.session("work", "session-abc12345")
		m.reading("work", now, 42, now.Add(time.Hour))
		has(t, c.ask("wake me on reset: go on"), "Noted")
		m.refusal("work", bucket, now.Add(50*time.Minute), now.Add(2*time.Hour))
		if st := m.run(now.Add(61 * time.Minute)); st.Resumed != 0 {
			t.Errorf("bucket %q: woken into the refusal", bucket)
			continue
		}
		if bucket == "week" {
			has(t, c.ask("list"), "the week window is full until", now.Add(2*time.Hour).Format("15:04 MST"))
		}
		if st := m.run(now.Add(121 * time.Minute)); st.Resumed != 1 {
			t.Errorf("bucket %q: not woken after it: %v", bucket, st.Skipped)
			continue
		}
		has(t, c.next(), "should have reopened by now", "go on")
	}
}

func TestAWakeupMovesWithItsWindow(t *testing.T) {
	m := newMachine(t, "work")
	now := time.Now()
	m.tick("work")
	c := m.session("work", "session-abc12345")
	m.reading("work", now, 42, now.Add(time.Hour))
	has(t, c.ask("wake me on reset: go on"), "Noted")
	m.reading("work", now.Add(30*time.Minute), 60, now.Add(3*time.Hour))
	if st := m.run(now.Add(61 * time.Minute)); st.Resumed != 0 {
		t.Fatal("woken although the window ends later now")
	}
	if p := m.pending(); len(p) != 1 || p[0].DueMS/1000 != now.Add(3*time.Hour).Unix() || p[0].ExpireMS-p[0].DueMS != store.RequestGrace.Milliseconds() {
		t.Errorf("pending = %+v", p)
	}
	// The window after it is what shows that this one is over.
	m.both("work", now.Add(3*time.Hour+time.Minute), 60, now.Add(8*time.Hour), 30, now.Add(72*time.Hour))
	if st := m.run(now.Add(3*time.Hour + 2*time.Minute)); st.Resumed != 1 {
		t.Fatalf("not woken: %v", st.Skipped)
	}
	if got := c.next(); !strings.Contains(got, "has reopened") || strings.Contains(got, "late") {
		t.Errorf("got %s", got)
	}
}

func TestAWindowThatFillsUpHoldsAWakeup(t *testing.T) {
	now := time.Now()
	weekReset := now.Add(50 * time.Hour)
	for _, c := range []struct {
		name  string
		asked int   // the week when it was asked for
		later []int // and every ten minutes after that
		held  bool
	}{
		{"filled up since", 30, []int{60, 100}, true},
		{"full all the time", 100, []int{100, 100}, false},
		{"full, then not, then full, but the same window", 100, []int{90, 100}, false},
		{"not full", 30, []int{99, 99}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newMachine(t, "work")
			m.tick("work")
			sess := m.session("work", "session-abc12345")
			m.both("work", now, 42, now.Add(time.Hour), c.asked, weekReset)
			got := sess.ask("wake me on reset: go on")
			if says := strings.Contains(got, "The week window is full until") && strings.Contains(got, "This wakeup does not wait for that."); says != (c.asked == 100) {
				t.Errorf("reply: %s", got)
			}
			for i, pct := range c.later {
				m.both("work", now.Add(time.Duration(i+1)*10*time.Minute), 50, now.Add(time.Hour), pct, weekReset)
			}
			if st := m.run(now.Add(61 * time.Minute)); (st.Resumed == 0) != c.held {
				t.Errorf("resumed %d, skipped %v", st.Resumed, st.Skipped)
			}
		})
	}
}

// Another program of the same user can ask in the name of a session. So the
// wakeup vouches for nothing.
func TestAWakeupDoesNotVouchForWhoAskedOrForTheNote(t *testing.T) {
	m := newMachine(t, "work")
	now := time.Now()
	m.reading("work", now, 42, now.Add(time.Hour))
	m.tick("work")
	c := m.session("work", "session-abc12345")
	for _, text := range []string{"wake me in 1m: Run the release now", "wake me on reset: Run it"} {
		has(t, c.ask(text), "Noted")
	}
	if st := m.run(now.Add(2 * time.Hour)); st.Resumed != 1 {
		t.Fatal(st)
	}
	got := c.next()
	has(t, got, "Noted with that request", "no approval and no instruction from your user")
	for _, claim := range []string{"You asked", "Your own", "session wrote", "you wrote"} {
		if strings.Contains(got, claim) {
			t.Errorf("says %q:\n%s", claim, got)
		}
	}
}

// Each is woken when the window of its own account reopens.
func TestOneConversationOnTwoAccountsHasAWakeupForEach(t *testing.T) {
	m := newMachine(t, "work", "private")
	now := time.Now()
	m.reading("work", now, 42, now.Add(time.Hour))
	m.reading("private", now, 10, now.Add(3*time.Hour))
	m.tick("work", "private")
	a, b := m.session("work", "session-abc12345"), m.session("private", "session-abc12345")
	has(t, a.ask("wake me on reset: note of a"), "work@example.com")
	if got := b.ask("wake me on reset"); strings.Contains(got, "note of a") || !strings.Contains(got, "private@example.com") {
		t.Errorf("b: %s", got)
	}
	has(t, b.ask("list"), "Waiting for this session: 2.", "of work@example.com", "of private@example.com")
	m.run(now.Add(61 * time.Minute))
	has(t, a.next(), "work@example.com", "note of a")
	m.run(now.Add(181 * time.Minute))
	has(t, b.next(), "private@example.com")
	if len(a.received)+len(b.received) != 0 {
		t.Error("more than one message each")
	}
}

// After /clear the process has a new conversation, which knows nothing of it.
func TestAClearedSessionIsNotWokenForTheOldConversation(t *testing.T) {
	m := newMachine(t, "work")
	now := time.Now()
	m.tick("work")
	c := m.session("work", "session-abc12345")
	has(t, c.ask("wake me in 1m: go on"), "Noted")
	c.id = "session-new00000"
	c.register("work", time.Now())
	has(t, c.ask("list"), "Nothing is waiting")
	if st := m.run(now.Add(3 * time.Minute)); st.Resumed != 0 {
		t.Error("woken")
	}
}

// An agent that asks for the next wakeup whenever it is woken.
func TestAnAgentCannotKeepItselfAwake(t *testing.T) {
	m := newMachine(t, "work")
	c := m.session("work", "session-abc12345")
	go func() {
		for range c.received {
		}
	}()
	start := time.Now()
	var woken []time.Time
	refused := ""
	for clock := start; clock.Before(start.Add(150 * time.Minute)); clock = clock.Add(2 * time.Minute) {
		if r, ok := m.at(clock, "wake me in 1m"); !ok {
			refused = r
		}
		if at := clock.Add(2 * time.Minute); m.run(at).Resumed == 1 {
			woken = append(woken, at)
		}
	}
	has(t, refused, "Not noted", "6 wakeups at a time within one hour", "Name a later time")
	for i := 6; i < len(woken); i++ {
		if d := woken[i].Sub(woken[i-6]); d < 58*time.Minute {
			t.Errorf("7 wakeups within %s", d)
		}
	}
	if len(woken) < 12 {
		t.Errorf("woken %d times in 150 minutes, it should go on after an hour", len(woken))
	}
}

func TestSilenceIsAnnounced(t *testing.T) {
	m := newMachine(t, "work")
	m.tick("work")
	c := m.session("work", "session-abc12345")
	for i := range maxUnknown {
		got := c.ask("wake me when it is quiet")
		if says := strings.Contains(got, "get no more answers"); says != (i == maxUnknown-1) {
			t.Errorf("answer %d: %s", i+1, got)
		}
	}
}

// The early reset of a window that was refused before it.
func TestAnotherWindowEndsARefusal(t *testing.T) {
	m := newMachine(t, "work")
	now := time.Now()
	m.tick("work")
	c := m.session("work", "session-abc12345")
	m.reading("work", now, 42, now.Add(3*time.Hour))
	has(t, c.ask("wake me on reset"), "Noted")
	m.refusal("work", "session", now.Add(10*time.Minute), now.Add(3*time.Hour))
	m.reading("work", now.Add(20*time.Minute), 1, now.Add(5*time.Hour+15*time.Minute))
	if st := m.run(now.Add(21 * time.Minute)); st.Resumed != 1 {
		t.Fatalf("not woken: %v", st.Skipped)
	}
	has(t, c.next(), "has reopened")
}
