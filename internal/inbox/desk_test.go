//go:build !windows

package inbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ccsock "github.com/PeterSR/claude-code-socket-transport"

	"github.com/PeterSR/claude-code-bloodhound/internal/account"
	"github.com/PeterSR/claude-code-bloodhound/internal/store"
	"github.com/PeterSR/claude-code-bloodhound/internal/usage"
)

func (m *machine) at(now time.Time, text string) (string, bool) {
	sess := ccsock.Session{SessionID: "session-abc12345", PID: 1, CWD: "/home/dev/myapp", Account: ccsock.Account{ConfigDir: m.dir("work")}}
	return Desk{Store: m.s, Now: func() time.Time { return now }}.Answer(context.Background(), sess, text)
}

func TestARequestThatCannotBeNotedSaysWhyAndWhatToDo(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		name    string
		prepare func(m *machine)
		ask     string
		want    []string
	}{
		{"no reading yet", func(m *machine) {}, "wake me on reset", []string{"no usage reading", "a few minutes", `"wake me at 15:30"`}},
		{"only a failed reading", func(m *machine) {
			_, _ = m.s.RecordUsage(context.Background(), m.accountID("work"), usage.Result{FetchedAt: now}, nil)
		}, "wake me on reset", []string{"no usage reading"}},
		{"reopened already", func(m *machine) { m.reading("work", now.Add(-time.Hour), 90, now.Add(-10*time.Minute)) },
			"wake me on reset", []string{"has reopened already, 10m ago"}},
		{"reset unknown", func(m *machine) {
			pct := 0
			_, _ = m.s.RecordUsage(context.Background(), m.accountID("work"), usage.Result{OK: true, FetchedAt: now, SessionPct: &pct, WeekPct: &pct}, nil)
		}, "wake me on reset", []string{"at 0%", "not known when it resets"}},
		{"no such limit", func(m *machine) {
			pct := 5
			_, _ = m.s.RecordUsage(context.Background(), m.accountID("work"), usage.Result{OK: true, FetchedAt: now, WeekPct: &pct}, nil)
		}, "wake me on reset", []string{"no 5h limit"}},
		{"no subscription although the account is known", func(m *machine) {
			_ = os.WriteFile(filepath.Join(m.dir("work"), ".claude.json"), []byte(`{}`), 0o600)
			if _, _, err := account.Observe(context.Background(), m.s, m.dir("work"), now); err != nil {
				m.t.Fatal(err)
			}
		}, "wake me on reset", []string{"does not run on a Claude subscription"}},
		{"another window refused until later", func(m *machine) {
			m.reading("work", now.Add(-6*time.Hour), 90, now.Add(-time.Hour))
			m.refusal("work", "week", now.Add(-time.Minute), now.Add(40*time.Hour))
		}, "wake me on reset", []string{"has reopened already, 1h ago"}},
		{"no subscription", func(m *machine) {
			_ = os.WriteFile(filepath.Join(m.dir("work"), ".claude.json"), []byte(`{}`), 0o600)
		}, "wake me on reset", []string{"does not run on a Claude subscription"}},
		{"account not seen", func(m *machine) {
			_ = os.WriteFile(filepath.Join(m.dir("work"), ".claude.json"), []byte(`{"oauthAccount":{"accountUuid":"new"}}`), 0o600)
		}, "wake me on reset", []string{"has not read the account", "a few minutes"}},
		{"in the past", func(m *machine) {}, "wake me at 2020-01-01 09:00", []string{"passed already", "today"}},
		{"too far", func(m *machine) {}, "wake me in 15 days", []string{"more than 14 days"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newMachine(t, "work")
			c.prepare(m)
			got, ok := m.at(now, c.ask)
			if ok || !strings.HasPrefix(got, "Not noted: ") {
				t.Errorf("ok = %v", ok)
			}
			has(t, got, c.want...)
			if p, _ := m.s.PendingWakeups(context.Background()); len(p) != 0 {
				t.Errorf("noted anyway: %+v", p)
			}
		})
	}
}

// A time does not depend on any limit, so it works without a subscription and
// before the first reading.
func TestATimeNeedsNoAccount(t *testing.T) {
	m := newMachine(t, "work")
	_ = os.WriteFile(filepath.Join(m.dir("work"), ".claude.json"), []byte(`{}`), 0o600)
	now := time.Now()
	got, ok := m.at(now, "wake me in 2h: look at the deploy")
	if !ok {
		t.Error("not noted")
	}
	has(t, got, "Noted", "look at the deploy", now.Add(2*time.Hour+time.Minute-1).Truncate(time.Minute).Format("15:04 MST"))
	for i := range store.MaxTimedWakeups - 1 {
		if _, ok := m.at(now.Add(time.Duration(i+1)*20*time.Minute), "wake me in 2h"); !ok {
			t.Errorf("%d refused", i)
		}
	}
	got, ok = m.at(now, "wake me in 9h")
	if ok {
		t.Error("one too many was noted")
	}
	has(t, got, "is the most", `"cancel <number>"`)
}

func TestARequestOnTopOfAPromiseSaysSo(t *testing.T) {
	m := newMachine(t, "work")
	now := time.Now()
	reset := now.Add(time.Hour)
	m.reading("work", now, 95, reset)
	if _, err := m.s.ArmWakeup(context.Background(), store.SessionWakeup{SessionUUID: "session-abc12345", Bucket: "session",
		AccountID: m.accountID("work"), Reason: "The 5h meter is at 95%.", ArmedMS: now.UnixMilli(), DueMS: reset.UnixMilli(), ExpireMS: reset.UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	got, _ := m.at(now, "list")
	has(t, got, "promised by bloodhound")
	got, ok := m.at(now, "wake me on reset")
	if !ok {
		t.Fatal(got)
	}
	has(t, got, "had promised that already", "still one wakeup")
}

// A refusal names the reset when the panel did not.
func TestTheResetOfARefusalIsUsed(t *testing.T) {
	m := newMachine(t, "work")
	now := time.Now()
	m.reading("work", now.Add(-6*time.Hour), 90, now.Add(-time.Hour))
	if _, err := m.s.DB.Exec(`INSERT INTO quota_signals (session_uuid, ts_unix_ms, kind, bucket, reset_ts_unix_ms, account_id)
		VALUES ('x', ?, 'rate_limited', 'session', ?, ?)`, now.UnixMilli(), now.Add(2*time.Hour).UnixMilli(), m.accountID("work")); err != nil {
		t.Fatal(err)
	}
	got, ok := m.at(now, "wake me on reset")
	if !ok {
		t.Error("not noted")
	}
	has(t, got, now.Add(2*time.Hour).Format("15:04 MST"))
}

// Two requests in one message change nothing, in no order.
func TestSeveralRequestsChangeNothing(t *testing.T) {
	m := newMachine(t, "work")
	now := time.Now()
	m.reading("work", now, 42, now.Add(time.Hour))
	got, ok := m.at(now, "wake me on reset\nwake me on week reset")
	if ok || len(m.pending()) != 0 {
		t.Errorf("done: %+v", m.pending())
	}
	has(t, got, "Nothing was changed", "one request per message")
}

// left goes by the same evidence as wakeups: a refusal counts while its window
// runs, and not until the end it named when the window was reset before that.
func TestLeftAfterAnEarlyReset(t *testing.T) {
	m := newMachine(t, "work")
	m.session("work", "session-abc12345")
	now := time.Now().Truncate(time.Second)
	end, week := now.Add(2*time.Hour), now.Add(80*time.Hour)
	m.both("work", now.Add(-60*time.Minute), 100, end, 40, week)
	m.refusal("work", "session", now.Add(-50*time.Minute), end)
	got, _ := m.at(now.Add(-45*time.Minute), "left")
	has(t, got, "requests are being refused", end.Format("15:04"))

	zero, forty := 0, 40
	for i := range 3 {
		if _, err := m.s.RecordUsage(context.Background(), m.accountID("work"), usage.Result{OK: true, Source: usage.SourceAPI,
			FetchedAt: now.Add(time.Duration(i-10) * time.Minute), SessionPct: &zero, WeekPct: &forty, WeekResetAt: &week}, nil); err != nil {
			t.Fatal(err)
		}
	}
	got, _ = m.at(now, "left")
	has(t, got, "100% of the 5h window (0% used).")

	next := now.Add(4*time.Hour + 55*time.Minute)
	m.both("work", now.Add(-time.Minute), 3, next, 40, week)
	got, _ = m.at(now, "left")
	has(t, got, "97% of the 5h window (3% used), resets", next.Format("15:04"))
	if strings.Contains(got, "refused") {
		t.Error(got)
	}
}
