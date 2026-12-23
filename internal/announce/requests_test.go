package announce

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/PeterSR/claude-code-bloodhound/internal/events"
	"github.com/PeterSR/claude-code-bloodhound/internal/notify"
	"github.com/PeterSR/claude-code-bloodhound/internal/store"
	"github.com/PeterSR/claude-code-bloodhound/internal/usage"
)

func asked(t *testing.T, s *store.Store, ctx context.Context, session, bucket string, at time.Time, due time.Duration, note string) store.SessionWakeup {
	t.Helper()
	w, err := s.RequestWakeup(ctx, store.SessionWakeup{
		SessionUUID: session, Cwd: "/home/dev/myapp", Bucket: bucket, AccountID: 1,
		AskedMS: at.UnixMilli(), DueMS: at.Add(due).UnixMilli(),
		ExpireMS: at.Add(due + store.RequestGrace).UnixMilli(), AskNote: note,
	})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func pass(t *testing.T, s *store.Store, ctx context.Context, opt Options) (Stats, []string) {
	t.Helper()
	rec := &recordingSender{}
	opt.Sender = rec
	st, err := Run(ctx, s, opt)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Errors) > 0 {
		t.Fatalf("errors: %v", st.Errors)
	}
	return st, rec.sent
}

// reads records what a poll of an account said. A nil reset is a window that has
// not begun.
func reads(t *testing.T, s *store.Store, ctx context.Context, acct int64, at time.Time, five int, fiveEnd *time.Time, week int, weekEnd time.Time) {
	t.Helper()
	r := usage.Result{OK: true, Source: usage.SourceAPI, FetchedAt: at, WeekPct: &week, WeekResetAt: &weekEnd}
	if fiveEnd != nil {
		r.SessionPct, r.SessionResetAt = &five, fiveEnd
	}
	if _, err := s.RecordUsage(ctx, acct, r, nil); err != nil {
		t.Fatal(err)
	}
}

// reopens records a reading that shows a 5h window which began at.
func reopens(t *testing.T, s *store.Store, ctx context.Context, acct int64, at time.Time) {
	t.Helper()
	end := at.Add(5 * time.Hour)
	reads(t, s, ctx, acct, at.Add(time.Minute), 1, &end, 30, at.Add(72*time.Hour))
}

func refuse(t *testing.T, s *store.Store, ctx context.Context, bucket string, at, until time.Time, overage bool) {
	t.Helper()
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO quota_signals (session_uuid, ts_unix_ms, kind, bucket, reset_ts_unix_ms, using_overage, account_id)
		VALUES ('session-abc12345', ?, 'rate_limited', ?, ?, ?, 1)`, at.UnixMilli(), bucket, until.UnixMilli(), overage); err != nil {
		t.Fatal(err)
	}
}

// No project asked for wakeups here and nothing was warned about.
func TestARequestIsKeptWithItsNoteAsAQuotation(t *testing.T) {
	s, ctx := announceStore(t)
	now := time.Now()
	sess := listening(t, "session-abc12345")
	gate := onMachine(t, sess)
	w := asked(t, s, ctx, sess.SessionID, "session", now.Add(-3*time.Hour), 3*time.Hour, "continue with the migration")

	st, sent := pass(t, s, ctx, Options{Now: now, Gate: gate})
	if st.Resumed != 1 || len(sent) != 1 {
		t.Fatalf("resumed %d, sent %v", st.Resumed, sent)
	}
	for _, want := range []string{"5h window", "reopened", "requested from bloodhound 3h ago", `quoted: "continue with the migration"`, "no instruction from your user"} {
		if !strings.Contains(sent[0], want) {
			t.Errorf("no %q in:\n%s", want, sent[0])
		}
	}
	if strings.Contains(sent[0], "late") {
		t.Errorf("on time, but says late:\n%s", sent[0])
	}
	if got := outcomeOf(t, s, ctx, w.ID); got.Outcome != store.WakeupDelivered {
		t.Errorf("outcome = %q", got.Outcome)
	}
	if _, again := pass(t, s, ctx, Options{Now: now.Add(time.Minute), Gate: gate}); len(again) != 0 {
		t.Errorf("woken twice: %v", again)
	}
}

// A laptop that was closed for the night: a promise is stale by then, but what
// the session asked for still arrives and says that it is late.
func TestARequestOutlivesTheGraceOfAPromise(t *testing.T) {
	s, ctx := announceStore(t)
	now := time.Now()
	sess := listening(t, "session-abc12345")
	gate := onMachine(t, sess)
	asked(t, s, ctx, sess.SessionID, "session", now.Add(-12*time.Hour), 3*time.Hour, "")
	_, sent := pass(t, s, ctx, Options{Now: now, Gate: gate})
	if len(sent) != 1 || !strings.Contains(sent[0], "9h late") {
		t.Errorf("sent %v", sent)
	}
}

func TestARequestIsNotSupersededByAnotherWindow(t *testing.T) {
	s, ctx := announceStore(t)
	now := time.Now()
	sess := listening(t, "session-abc12345")
	gate := onMachine(t, sess)
	asked(t, s, ctx, sess.SessionID, "session", now.Add(-time.Hour), time.Hour, "")
	week := asked(t, s, ctx, sess.SessionID, "week", now.Add(-time.Hour), 48*time.Hour, "")
	if _, sent := pass(t, s, ctx, Options{Now: now, Gate: gate}); len(sent) != 1 || !strings.Contains(sent[0], "5h window") {
		t.Errorf("sent %v", sent)
	}
	if got := outcomeOf(t, s, ctx, week.ID); got.Outcome != "" {
		t.Errorf("the week resolved as %q", got.Outcome)
	}
}

// Asking for the week says nothing about the week being shut, so it does not
// hold back a promise for the 5h window either.
func TestARequestForTheWeekLeavesAPromiseAlone(t *testing.T) {
	s, ctx := announceStore(t)
	now := time.Now()
	sess := listening(t, "session-abc12345")
	gate := onMachine(t, sess)
	promised(t, s, ctx, sess.SessionID, "session", now.Add(-time.Hour), time.Hour)
	asked(t, s, ctx, sess.SessionID, "week", now.Add(-time.Hour), 48*time.Hour, "")
	if _, sent := pass(t, s, ctx, Options{Now: now, Gate: gate}); len(sent) != 1 {
		t.Errorf("sent %v", sent)
	}
}

func TestEverythingDueForASessionIsOneMessage(t *testing.T) {
	s, ctx := announceStore(t)
	now := time.Now()
	sess := listening(t, "session-abc12345")
	gate := onMachine(t, sess)
	then := now.Add(-5 * time.Hour)
	promised(t, s, ctx, sess.SessionID, "week", then, 4*time.Hour)
	asked(t, s, ctx, sess.SessionID, "session", then, 3*time.Hour, "first")
	asked(t, s, ctx, sess.SessionID, store.BucketTime, then, 5*time.Hour, "second")
	st, sent := pass(t, s, ctx, Options{Now: now, Gate: gate})
	if st.Resumed != 1 || len(sent) != 1 {
		t.Fatalf("resumed %d, sent %v", st.Resumed, sent)
	}
	for _, want := range []string{"first", "second", "week window should have reopened"} {
		if !strings.Contains(sent[0], want) {
			t.Errorf("no %q in:\n%s", want, sent[0])
		}
	}
	if pending, _ := s.PendingWakeups(ctx); len(pending) != 0 {
		t.Errorf("still pending: %+v", pending)
	}
}

// The wakeup would start a turn that is refused, and take the note with it.
func TestARequestWaitsWhileAWindowRefusesRequests(t *testing.T) {
	for _, c := range []struct {
		name, refused string
		until         time.Duration
		overage       bool
		early         bool
		held          bool
	}{
		{"the week is used up", "week", 50 * time.Hour, false, false, true},
		{"a refusal without a window is no evidence", "", 50 * time.Hour, false, false, false},
		{"the window itself is used up", "session", 2 * time.Hour, false, false, true},
		{"the week is billed as extra usage", "week", 50 * time.Hour, true, false, false},
		{"the window itself, which has reopened early", "session", 2 * time.Hour, false, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, ctx := announceStore(t)
			now := time.Now()
			sess := listening(t, "session-abc12345")
			gate := onMachine(t, sess)
			w := asked(t, s, ctx, sess.SessionID, "session", now.Add(-time.Hour), time.Hour, "go on")
			until := now.Add(c.until)
			refuse(t, s, ctx, c.refused, now.Add(-10*time.Minute), until, c.overage)
			if c.early {
				reopens(t, s, ctx, 1, now.Add(-5*time.Minute))
			}
			_, sent := pass(t, s, ctx, Options{Now: now, Gate: gate})
			if held := len(sent) == 0; held != c.held {
				t.Fatalf("held = %v, sent %v", held, sent)
			}
			if !c.held {
				return
			}
			if got := outcomeOf(t, s, ctx, w.ID); c.refused == "week" && !strings.Contains(got.Note, "the week window is full until") {
				t.Errorf("note = %q", got.Note)
			}
			// Two days later it is not stale, because it was held.
			_, sent = pass(t, s, ctx, Options{Now: until.Add(time.Minute), Gate: gate})
			if len(sent) != 1 || !strings.Contains(sent[0], "go on") || strings.Contains(sent[0], "late") != (c.refused == "week") {
				t.Errorf("after it reopened: %v", sent)
			}
			if got := outcomeOf(t, s, ctx, w.ID); got.Outcome != store.WakeupDelivered || got.Note != "" {
				t.Errorf("outcome = %q, note %q", got.Outcome, got.Note)
			}
		})
	}
}

// The laptop was closed when the window reopened, and the one after it is used
// up by now.
func TestALateRequestWaitsForTheWindowAfterItsOwn(t *testing.T) {
	s, ctx := announceStore(t)
	now := time.Now()
	sess := listening(t, "session-abc12345")
	gate := onMachine(t, sess)
	asked(t, s, ctx, sess.SessionID, "session", now.Add(-6*time.Hour), 2*time.Hour, "")
	refuse(t, s, ctx, "session", now.Add(-time.Hour), now.Add(time.Hour), false)
	if _, sent := pass(t, s, ctx, Options{Now: now, Gate: gate}); len(sent) != 0 {
		t.Errorf("woken into a refusal: %v", sent)
	}
	if _, sent := pass(t, s, ctx, Options{Now: now.Add(61 * time.Minute), Gate: gate}); len(sent) != 1 {
		t.Errorf("sent %v", sent)
	}
}

// A reading from before a wakeup was noted is not news to it, and a
// window.reset event says nothing at all.
func TestAnOldResetDoesNotWakeANewerWakeup(t *testing.T) {
	for _, kind := range []string{"request", "promise"} {
		t.Run(kind, func(t *testing.T) {
			s, ctx := announceStore(t)
			now := time.Now()
			a, b := listening(t, "session-abc12345"), listening(t, "session-def67890")
			gate := onMachine(t, a, b)
			promised(t, s, ctx, a.SessionID, "week", now.Add(-5*time.Hour), 24*time.Hour)
			reopens(t, s, ctx, 1, now.Add(-2*time.Hour))
			if kind == "request" {
				asked(t, s, ctx, b.SessionID, "session", now.Add(-time.Hour), 4*time.Hour, "")
			} else {
				promised(t, s, ctx, b.SessionID, "session", now.Add(-time.Hour), 4*time.Hour)
			}
			if _, err := events.AppendTx(ctx, s.DB, now.UnixMilli(), "window.reset", events.Scope{Bucket: "session", Account: 1}, nil); err != nil {
				t.Fatal(err)
			}
			if _, sent := pass(t, s, ctx, Options{Now: now, Gate: gate}); len(sent) != 0 {
				t.Errorf("woken by a reset from before it asked: %v", sent)
			}
		})
	}
}

// A process that was killed leaves its entry behind, and the conversation goes
// on under another pid.
func TestAResumedSessionIsWokenThroughItsLiveEntry(t *testing.T) {
	for _, name := range []string{"dead first", "dead last"} {
		t.Run(name, func(t *testing.T) {
			s, ctx := announceStore(t)
			now := time.Now()
			live := listening(t, "session-abc12345")
			dead := live
			dead.SocketPath += ".gone"
			gate := onMachine(t, dead, live)
			if name == "dead last" {
				gate = onMachine(t, live, dead)
			}
			asked(t, s, ctx, live.SessionID, "session", now.Add(-time.Hour), time.Hour, "")
			if _, sent := pass(t, s, ctx, Options{Now: now, Gate: gate}); len(sent) != 1 {
				t.Errorf("sent %v", sent)
			}
		})
	}
}

// A promise is woken into a refusal no more than a request is. It proves nothing
// about requests being accepted, so when it was refused does not matter.
func TestAPromiseIsHeldByARefusal(t *testing.T) {
	for _, before := range []time.Duration{10 * time.Minute, 2 * time.Hour} {
		s, ctx := announceStore(t)
		now := time.Now()
		sess := listening(t, "session-abc12345")
		gate := onMachine(t, sess)
		id := promised(t, s, ctx, sess.SessionID, "session", now.Add(-time.Hour), time.Hour)
		until := now.Add(50 * time.Hour)
		refuse(t, s, ctx, "week", now.Add(-before), until, false)
		if _, sent := pass(t, s, ctx, Options{Now: now, Gate: gate}); len(sent) != 0 {
			t.Fatalf("refused %s before: %v", before, sent)
		}
		// It goes stale as long after the hold as it would have after its own
		// window.
		if w := outcomeOf(t, s, ctx, id); w.ExpireMS != until.UnixMilli()+store.PromiseGrace.Milliseconds() {
			t.Errorf("expires %s after the week reopens", time.Duration(w.ExpireMS-until.UnixMilli())*time.Millisecond)
		}
		if _, sent := pass(t, s, ctx, Options{Now: until.Add(time.Minute), Gate: gate}); len(sent) != 1 {
			t.Errorf("after the week reopened: %v", sent)
		}
	}
}

// A promise proves nothing about requests being accepted, so a full window holds
// it also when it was full before.
func TestAPromiseIsHeldByAFullWindow(t *testing.T) {
	s, ctx := announceStore(t)
	now := time.Now()
	sess := listening(t, "session-abc12345")
	gate := onMachine(t, sess)
	meter := func(at time.Time, week int) {
		t.Helper()
		five, r, wr := 90, now, now.Add(50*time.Hour)
		if _, err := s.RecordUsage(ctx, 1, usage.Result{OK: true, Source: usage.SourceAPI, FetchedAt: at, SessionPct: &five, SessionResetAt: &r, WeekPct: &week, WeekResetAt: &wr}, nil); err != nil {
			t.Fatal(err)
		}
	}
	meter(now.Add(-70*time.Minute), 100)
	promised(t, s, ctx, sess.SessionID, "session", now.Add(-time.Hour), time.Hour)
	meter(now.Add(-30*time.Minute), 100)
	if _, sent := pass(t, s, ctx, Options{Now: now, Gate: gate}); len(sent) != 0 {
		t.Errorf("woken into a full week: %v", sent)
	}
}

// Low priority carries the session that accepted it through the 5h window, and
// nobody through the week.
func TestLowPriorityCarriesASessionThroughTheFiveHourWindowOnly(t *testing.T) {
	for _, c := range []struct {
		bucket, accepted string
		held             bool
	}{
		{"session", "session-abc12345", false},
		{"week", "session-abc12345", true},
		{"session", "session-def67890", true},
	} {
		s, ctx := announceStore(t)
		now := time.Now()
		sess := listening(t, "session-abc12345")
		gate := onMachine(t, sess)
		asked(t, s, ctx, sess.SessionID, store.BucketTime, now.Add(-time.Hour), time.Hour, "")
		refuse(t, s, ctx, c.bucket, now.Add(-10*time.Minute), now.Add(2*time.Hour), false)
		if _, err := s.DB.ExecContext(ctx, `INSERT INTO quota_signals (session_uuid, ts_unix_ms, kind, account_id)
			VALUES (?, ?, 'low_priority_on', 1)`, c.accepted, now.Add(-9*time.Minute).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if _, sent := pass(t, s, ctx, Options{Now: now, Gate: gate}); (len(sent) == 0) != c.held {
			t.Errorf("%+v: sent %v", c, sent)
		}
	}
}

// The same window, but of an account the session does not spend.
func TestARefusalOnAnotherAccountHoldsNothing(t *testing.T) {
	s, ctx := announceStore(t)
	now := time.Now()
	sess := listening(t, "session-abc12345")
	gate := onMachine(t, sess)
	asked(t, s, ctx, sess.SessionID, "session", now.Add(-time.Hour), time.Hour, "")
	refuse(t, s, ctx, "session", now.Add(-10*time.Minute), now.Add(2*time.Hour), false)
	if _, err := s.DB.ExecContext(ctx, `UPDATE quota_signals SET account_id = 2`); err != nil {
		t.Fatal(err)
	}
	if _, sent := pass(t, s, ctx, Options{Now: now, Gate: gate}); len(sent) != 1 {
		t.Errorf("sent %v", sent)
	}
}

// The window a promise waits for is the one it was made about, also when the
// session has worked on another account since.
func TestAPromiseKeepsTheAccountItWasMadeFor(t *testing.T) {
	s, ctx := announceStore(t)
	now := time.Now()
	sess := listening(t, "session-abc12345")
	gate := onMachine(t, sess)
	if err := arm(ctx, s, sess, 2, now.Add(-time.Hour), armPlan{Bucket: "session", At: now.Add(2 * time.Hour), Reason: "why"}); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.PendingWakeups(ctx); len(p) != 1 || p[0].AccountID != 2 {
		t.Fatalf("pending = %+v", p)
	}
	reopens(t, s, ctx, 1, now.Add(-2*time.Minute)) // which its newest turn is on
	if _, sent := pass(t, s, ctx, Options{Now: now, Gate: gate}); len(sent) != 0 {
		t.Errorf("woken by a reset of another account: %v", sent)
	}
	reopens(t, s, ctx, 2, now.Add(-2*time.Minute))
	if _, sent := pass(t, s, ctx, Options{Now: now, Gate: gate}); len(sent) != 1 || !strings.Contains(sent[0], "has reopened") {
		t.Errorf("sent %v", sent)
	}
}

// Asked again after the window reset, it waits for the one after.
func TestAskingAgainForgetsTheResetBefore(t *testing.T) {
	s, ctx := announceStore(t)
	now := time.Now()
	sess := listening(t, "session-abc12345")
	gate := onMachine(t, sess)
	asked(t, s, ctx, sess.SessionID, "session", now.Add(-2*time.Hour), time.Hour, "")
	reopens(t, s, ctx, 1, now.Add(-time.Hour))
	asked(t, s, ctx, sess.SessionID, "session", now.Add(-time.Minute), 4*time.Hour, "")
	if _, sent := pass(t, s, ctx, Options{Now: now, Gate: gate}); len(sent) != 0 {
		t.Errorf("woken by the reset before: %v", sent)
	}
}

type sendError struct{ err error }

func (f sendError) Send(context.Context, notify.Target, string) (string, error) { return "", f.err }

// Only what certainly never reached the socket is sent again.
func TestWhatAFailedSendLeavesBehind(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "unix", Err: syscall.ECONNREFUSED}
	for _, kind := range []string{"request", "promise"} {
		for _, c := range []struct {
			err     error
			outcome string
		}{
			{fmt.Errorf("connecting: %w", refused), ""},
			{fmt.Errorf("%w: gone", notify.ErrNoSuchSession), ""},
			{fmt.Errorf("%w: x", notify.ErrRegistry), ""},
			{&net.OpError{Op: "read", Net: "unix", Err: os.ErrDeadlineExceeded}, store.WakeupUnconfirmed},
			{&net.OpError{Op: "write", Net: "unix", Err: syscall.EPIPE}, store.WakeupUnconfirmed},
			{errors.New("anything else"), store.WakeupUnconfirmed},
		} {
			s, ctx := announceStore(t)
			now := time.Now()
			sess := listening(t, "session-abc12345")
			gate := onMachine(t, sess)
			var id int64
			if kind == "request" {
				id = asked(t, s, ctx, sess.SessionID, store.BucketTime, now.Add(-time.Hour), time.Hour, "").ID
			} else {
				id = promised(t, s, ctx, sess.SessionID, "session", now.Add(-time.Hour), time.Hour)
			}
			st, err := Run(ctx, s, Options{Now: now, Gate: gate, Sender: sendError{c.err}})
			if err != nil {
				t.Fatal(err)
			}
			if w := outcomeOf(t, s, ctx, id); w.Outcome != c.outcome || (c.outcome != "") != (len(st.Errors) == 1) {
				t.Errorf("%s, %v: outcome %q, errors %v", kind, c.err, w.Outcome, st.Errors)
			}
			want := 0
			if c.outcome == "" {
				want = 1
			}
			if _, sent := pass(t, s, ctx, Options{Now: now.Add(time.Minute), Gate: gate}); len(sent) != want {
				t.Errorf("%s, %v: %d sent in the next pass, want %d", kind, c.err, len(sent), want)
			}
		}
	}
}

// stopping is a sender during whose send the daemon is told to stop.
type stopping struct{ stop context.CancelFunc }

func (s stopping) Send(context.Context, notify.Target, string) (string, error) {
	s.stop()
	return "msg-id", nil
}

func TestASendIsWrittenDownWhileTheDaemonStops(t *testing.T) {
	s, ctx := announceStore(t)
	now := time.Now()
	sess := listening(t, "session-abc12345")
	w := asked(t, s, ctx, sess.SessionID, store.BucketTime, now.Add(-time.Hour), time.Hour, "")
	running, stop := context.WithCancel(ctx)
	defer stop()
	_, _ = Run(running, s, Options{Now: now, Gate: onMachine(t, sess), Sender: stopping{stop}}) // what comes after the send may fail
	if got := outcomeOf(t, s, ctx, w.ID); got.Outcome != store.WakeupDelivered {
		t.Errorf("outcome %q, note %q", got.Outcome, got.Note)
	}
}

// The grace counts from the end of the hold, and no pass has to see that end: a
// day for a request, six hours for a promise.
func TestTheGraceCountsFromTheEndOfAHold(t *testing.T) {
	for _, c := range []struct {
		kind  string
		after time.Duration
		sent  bool
	}{
		{"request", 23 * time.Hour, true},
		{"request", 25 * time.Hour, false},
		{"promise", 5 * time.Hour, true},
		{"promise", 7 * time.Hour, false},
	} {
		s, ctx := announceStore(t)
		now := time.Now()
		sess := listening(t, "session-abc12345")
		gate := onMachine(t, sess)
		until := now.Add(50 * time.Hour)
		if c.kind == "request" {
			asked(t, s, ctx, sess.SessionID, "session", now.Add(-time.Hour), time.Hour, "")
		} else {
			promised(t, s, ctx, sess.SessionID, "session", now.Add(-time.Hour), time.Hour)
		}
		refuse(t, s, ctx, "week", now.Add(-10*time.Minute), until, false)
		if _, sent := pass(t, s, ctx, Options{Now: now, Gate: gate}); len(sent) != 0 {
			t.Errorf("%s: not held: %v", c.kind, sent)
		}
		if _, sent := pass(t, s, ctx, Options{Now: until.Add(c.after), Gate: gate}); (len(sent) == 1) != c.sent {
			t.Errorf("%s, %s after the hold: sent %v, want %v", c.kind, c.after, sent, c.sent)
		}
	}
}

// The first reading of a window can be the one that is warned about.
func TestAPromiseNoticesRoomAfterASingleReading(t *testing.T) {
	s, ctx := announceStore(t)
	now := time.Now()
	sess := listening(t, "session-abc12345")
	gate := onMachine(t, sess)
	end := now.Add(4 * time.Hour)
	reads(t, s, ctx, 1, now, 95, &end, 30, now.Add(72*time.Hour))
	if err := arm(ctx, s, sess, 1, now, armPlan{Bucket: "session", At: end, SeenMS: now.UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{0, 1} {
		at := now.Add(time.Duration(i+1) * 5 * time.Minute)
		reads(t, s, ctx, 1, at, 3, &end, 30, now.Add(72*time.Hour))
		if _, sent := pass(t, s, ctx, Options{Now: at, Gate: gate}); len(sent) != want || want == 1 && !strings.Contains(sent[0], "has room again: it was read at 3%") {
			t.Errorf("after %d low readings: %v", i+1, sent)
		}
	}
}

// Extra usage pays for a full week from the start, so nothing is ever refused and
// nothing says so. That turns go on being served does.
func TestAFullWeekThatExtraUsagePaysForHoldsNothing(t *testing.T) {
	for _, served := range []bool{true, false} {
		s, ctx := announceStore(t)
		now := time.Now().Truncate(time.Second)
		sess := listening(t, "session-abc12345")
		gate := onMachine(t, sess)
		end, week := now.Add(time.Hour), now.Add(120*time.Hour)
		reads(t, s, ctx, 1, now.Add(-5*time.Minute), 94, &end, 100, week)
		reads(t, s, ctx, 1, now, 95, &end, 100, week)
		promised(t, s, ctx, sess.SessionID, "session", now, time.Hour)
		if served {
			if _, err := s.DB.ExecContext(ctx, `UPDATE accounts SET last_seen_ms = ? WHERE id = 1`, end.UnixMilli()); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DB.ExecContext(ctx, `INSERT INTO turns (session_uuid, turn_idx, ts, ts_unix_ms, model, input_tokens, output_tokens,
				cache_read, cache_create_5m, cache_create_1h, gap_s, classification, project, source_path_hash, account_id)
				VALUES ('other', 0, '', ?, 'some-model', 1, 1, 0, 0, 0, 0, 'normal', 'p', 'h', 1)`, now.Add(11*time.Minute).UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}
		next := end.Add(5 * time.Hour)
		reads(t, s, ctx, 1, end.Add(time.Minute), 1, &next, 100, week)
		if _, sent := pass(t, s, ctx, Options{Now: end.Add(2 * time.Minute), Gate: gate}); (len(sent) == 1) != served {
			t.Errorf("served = %v: sent %v", served, sent)
		}
	}
}

// Nobody is there in the one pass after the window reopened, and then the week
// is full for two days.
func TestAHoldAfterAnAttemptDoesNotUseUpTheGrace(t *testing.T) {
	s, ctx := announceStore(t)
	now := time.Now().Truncate(time.Second)
	sess := listening(t, "session-abc12345")
	end, week := now.Add(time.Hour), now.Add(50*time.Hour)
	reads(t, s, ctx, 1, now, 100, &end, 90, week)
	w := asked(t, s, ctx, sess.SessionID, "session", now, time.Hour, "go on")
	gate := onMachine(t)
	pass(t, s, ctx, Options{Now: end.Add(time.Minute), Gate: gate})
	gate = onMachine(t, sess)
	next := end.Add(5 * time.Hour)
	reads(t, s, ctx, 1, end.Add(2*time.Minute), 1, &next, 100, week)
	for at := end.Add(3 * time.Minute); at.Before(week); at = at.Add(time.Hour) {
		if _, sent := pass(t, s, ctx, Options{Now: at, Gate: gate}); len(sent) > 0 {
			t.Fatalf("not held at %s: %v", at.Sub(now), sent)
		}
	}
	if _, sent := pass(t, s, ctx, Options{Now: week.Add(time.Minute), Gate: gate}); len(sent) != 1 {
		t.Errorf("after the week reopened: sent %v, %+v", sent, outcomeOf(t, s, ctx, w.ID))
	}
}
