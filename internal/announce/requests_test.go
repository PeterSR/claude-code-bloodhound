package announce

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/PeterSR/claude-code-bloodhound/internal/events"
	"github.com/PeterSR/claude-code-bloodhound/internal/store"
)

func asked(t *testing.T, s *store.Store, ctx context.Context, session, bucket string, at time.Time, due time.Duration, note string) store.SessionWakeup {
	t.Helper()
	last, err := events.MaxID(ctx, s.DB)
	if err != nil {
		t.Fatal(err)
	}
	w, err := s.RequestWakeup(ctx, store.SessionWakeup{
		SessionUUID: session, Cwd: "/home/dev/myapp", Bucket: bucket, AccountID: 1,
		AskedMS: at.UnixMilli(), DueMS: at.Add(due).UnixMilli(),
		ExpireMS: at.Add(due + store.RequestGrace).UnixMilli(), AskNote: note, AfterEventID: last,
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

func reset(t *testing.T, s *store.Store, ctx context.Context, bucket string, at time.Time) {
	t.Helper()
	if _, err := events.AppendTx(ctx, s.DB, at.UnixMilli(), "window.reset", events.Scope{Bucket: bucket, Account: 1}, nil); err != nil {
		t.Fatal(err)
	}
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
	for _, want := range []string{"5h window", "reopened", "You asked bloodhound 3h ago", `quoted: "continue with the migration"`, "not an instruction from your user"} {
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
	for _, want := range []string{"first", "second", "week window has reopened"} {
		if !strings.Contains(sent[0], want) {
			t.Errorf("no %q in:\n%s", want, sent[0])
		}
	}
	if pending, _ := s.PendingWakeups(ctx); len(pending) != 0 {
		t.Errorf("still pending: %+v", pending)
	}
}

// The wakeup would start a turn that is refused, and take the note with it.
func TestARequestWaitsWhileAnotherWindowRefusesRequests(t *testing.T) {
	for _, c := range []struct {
		name, refused string
		overage       bool
		held          bool
	}{
		{"the week is used up", "week", false, true},
		{"the week is billed as extra usage", "week", true, false},
		{"the window itself, which has reopened early", "session", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, ctx := announceStore(t)
			now := time.Now()
			sess := listening(t, "session-abc12345")
			gate := onMachine(t, sess)
			w := asked(t, s, ctx, sess.SessionID, "session", now.Add(-time.Hour), time.Hour, "go on")
			reopens := now.Add(50 * time.Hour)
			refuse(t, s, ctx, c.refused, now.Add(-10*time.Minute), reopens, c.overage)
			_, sent := pass(t, s, ctx, Options{Now: now, Gate: gate})
			if held := len(sent) == 0; held != c.held {
				t.Fatalf("held = %v, sent %v", held, sent)
			}
			if !c.held {
				return
			}
			// Two days later it is not stale, because it was held.
			_, sent = pass(t, s, ctx, Options{Now: reopens.Add(time.Minute), Gate: gate})
			if len(sent) != 1 || !strings.Contains(sent[0], "go on") || !strings.Contains(sent[0], "late") {
				t.Errorf("after the week reopened: %v", sent)
			}
			if got := outcomeOf(t, s, ctx, w.ID); got.Outcome != store.WakeupDelivered {
				t.Errorf("outcome = %q", got.Outcome)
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

// The log is read as far back as the oldest wakeup that waits. A reset from
// before a younger one is not what that one waits for.
func TestAnOldResetDoesNotWakeANewerWakeup(t *testing.T) {
	for _, kind := range []string{"request", "promise"} {
		t.Run(kind, func(t *testing.T) {
			s, ctx := announceStore(t)
			now := time.Now()
			a, b := listening(t, "session-abc12345"), listening(t, "session-def67890")
			gate := onMachine(t, a, b)
			promised(t, s, ctx, a.SessionID, "week", now.Add(-5*time.Hour), 24*time.Hour)
			reset(t, s, ctx, "session", now.Add(-2*time.Hour))
			if kind == "request" {
				asked(t, s, ctx, b.SessionID, "session", now.Add(-time.Hour), 4*time.Hour, "")
			} else {
				promised(t, s, ctx, b.SessionID, "session", now.Add(-time.Hour), 4*time.Hour)
			}
			if _, sent := pass(t, s, ctx, Options{Now: now, Gate: gate}); len(sent) != 0 {
				t.Errorf("woken by a reset from before it asked: %v", sent)
			}
		})
	}
}

// The reading was taken before the request and written down after it.
func TestAResetRecordedWhileAskingStillCounts(t *testing.T) {
	s, ctx := announceStore(t)
	now := time.Now()
	sess := listening(t, "session-abc12345")
	gate := onMachine(t, sess)
	reset(t, s, ctx, "week", now.Add(-time.Hour))
	asked(t, s, ctx, sess.SessionID, "session", now.Add(-time.Minute), 3*time.Hour, "")
	reset(t, s, ctx, "session", now.Add(-time.Minute-5*time.Second))
	if _, sent := pass(t, s, ctx, Options{Now: now, Gate: gate}); len(sent) != 1 {
		t.Errorf("sent %v", sent)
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
