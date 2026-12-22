package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func aRequest(session, bucket string, now time.Time, due time.Duration, note string) SessionWakeup {
	w := aWakeup(session, bucket, now, due)
	w.Reason = ""
	w.AccountID = 1
	w.AskedMS = now.UnixMilli()
	w.AskNote = note
	w.ExpireMS = now.Add(due + 24*time.Hour).UnixMilli()
	return w
}

func TestAPromiseAndARequestForOneWindowAreOneWakeup(t *testing.T) {
	now := time.Now()
	promise := aWakeup("session-abc12345", "session", now, time.Hour)
	promise.AccountID = 1
	request := aRequest("session-abc12345", "session", now.Add(time.Minute), 2*time.Hour, "go on with the migration")

	for _, order := range []string{"promise first", "request first"} {
		t.Run(order, func(t *testing.T) {
			s, ctx := budgetStore(t)
			arm := func() {
				if _, err := s.ArmWakeup(ctx, promise); err != nil {
					t.Fatal(err)
				}
			}
			ask := func() {
				if _, err := s.RequestWakeup(ctx, request); err != nil {
					t.Fatal(err)
				}
			}
			wantDue := request.DueMS
			if order == "promise first" {
				arm()
				ask()
			} else {
				ask()
				arm()
				wantDue = promise.DueMS
			}
			pending, err := s.PendingWakeups(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(pending) != 1 {
				t.Fatalf("pending = %d, want one", len(pending))
			}
			w := pending[0]
			if !w.Asked() || w.AskNote != request.AskNote || w.Reason != promise.Reason || w.DueMS != wantDue {
				t.Errorf("merged into %+v", w)
			}
			if grace := w.ExpireMS - w.DueMS; grace != (24 * time.Hour).Milliseconds() {
				t.Errorf("grace = %s, want the one of a request", time.Duration(grace)*time.Millisecond)
			}
		})
	}
}

// A promise reads the account of the session's newest turn, which lags behind a
// session that was moved to another account. It must not move the deadline of a
// request to the wrong meter: each account's window has a wakeup of its own.
func TestAPromiseOnAnotherAccountLeavesARequestAlone(t *testing.T) {
	s, ctx := budgetStore(t)
	now := time.Now()
	request := aRequest("session-abc12345", "session", now, 2*time.Hour, "")
	request.AccountID = 2
	if _, err := s.RequestWakeup(ctx, request); err != nil {
		t.Fatal(err)
	}
	promise := aWakeup("session-abc12345", "session", now, time.Hour)
	promise.AccountID = 1
	if _, err := s.ArmWakeup(ctx, promise); err != nil {
		t.Fatal(err)
	}
	pending, _ := s.PendingWakeups(ctx)
	if len(pending) != 2 || pending[0].AccountID != 1 || pending[0].Asked() || pending[1].DueMS != request.DueMS || pending[1].AccountID != 2 || pending[1].Reason != "" {
		t.Errorf("pending = %+v", pending)
	}

	// And the other way round.
	promise.SessionUUID = "session-def67890"
	if _, err := s.ArmWakeup(ctx, promise); err != nil {
		t.Fatal(err)
	}
	request.SessionUUID = promise.SessionUUID
	got, err := s.RequestWakeup(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if got.AccountID != 2 || got.DueMS != request.DueMS || got.Reason != "" {
		t.Errorf("request over a promise = %+v", got)
	}
}

func TestAskingAgainKeepsTheNoteUnlessThereIsANewOne(t *testing.T) {
	s, ctx := budgetStore(t)
	now := time.Now()
	for _, c := range []struct{ note, want string }{{"first", "first"}, {"", "first"}, {"second", "second"}} {
		got, err := s.RequestWakeup(ctx, aRequest("session-abc12345", "week", now, time.Hour, c.note))
		if err != nil {
			t.Fatal(err)
		}
		if got.AskNote != c.want {
			t.Errorf("after %q the note is %q, want %q", c.note, got.AskNote, c.want)
		}
	}
	if pending, _ := s.PendingWakeups(ctx); len(pending) != 1 {
		t.Errorf("pending = %d, want 1", len(pending))
	}
}

func TestTimedWakeupsAreOnePerMomentAndBounded(t *testing.T) {
	s, ctx := budgetStore(t)
	now := time.Now()
	for i := range MaxTimedWakeups {
		if _, err := s.RequestWakeup(ctx, aRequest("session-abc12345", BucketTime, now, time.Duration(i+1)*time.Hour, "")); err != nil {
			t.Fatal(err)
		}
	}
	// The same moment again is the same wakeup, also when the limit is reached.
	if _, err := s.RequestWakeup(ctx, aRequest("session-abc12345", BucketTime, now, time.Hour, "again")); err != nil {
		t.Errorf("the same moment again: %v", err)
	}
	if _, err := s.RequestWakeup(ctx, aRequest("session-abc12345", BucketTime, now, 90*time.Minute, "")); err != ErrTooManyWakeups {
		t.Errorf("one too many: %v", err)
	}
	if _, err := s.RequestWakeup(ctx, aRequest("session-def67890", BucketTime, now, 90*time.Minute, "")); err != nil {
		t.Errorf("another session is not bounded by the first: %v", err)
	}
	mine, err := s.PendingWakeupsFor(ctx, "session-abc12345")
	if err != nil || len(mine) != MaxTimedWakeups {
		t.Errorf("pending = %d, %v", len(mine), err)
	}
}

func TestASessionCancelsOnlyItsOwn(t *testing.T) {
	s, ctx := budgetStore(t)
	now := time.Now()
	mine, _ := s.RequestWakeup(ctx, aRequest("session-abc12345", "session", now, time.Hour, ""))
	theirs, _ := s.RequestWakeup(ctx, aRequest("session-def67890", "session", now, time.Hour, ""))
	if ok, err := s.CancelWakeupFor(ctx, "session-abc12345", theirs.ID, now.UnixMilli()); err != nil || ok {
		t.Errorf("cancelled another session's wakeup: %v %v", ok, err)
	}
	if ok, err := s.CancelWakeupFor(ctx, "session-abc12345", mine.ID, now.UnixMilli()); err != nil || !ok {
		t.Errorf("own wakeup not cancelled: %v %v", ok, err)
	}
	pending, _ := s.PendingWakeups(ctx)
	if len(pending) != 1 || pending[0].ID != theirs.ID {
		t.Errorf("pending = %+v", pending)
	}
}

func TestAnUpdateNeedsTheWakeupItWasMadeFrom(t *testing.T) {
	s, ctx := budgetStore(t)
	w, err := s.RequestWakeup(ctx, aRequest("session-abc12345", "session", time.Now(), time.Hour, ""))
	if err != nil {
		t.Fatal(err)
	}
	moved := w
	moved.DueMS, moved.SinceMS, moved.PeakPct, moved.ExpireMS, moved.Note = w.DueMS+1, w.SinceMS+2, 3, w.ExpireMS+4, "why"
	if err := s.UpdateWakeup(ctx, w, moved); err != nil {
		t.Fatal(err)
	}
	again := w // read before that, and so out of date
	again.Note = "late"
	if err := s.UpdateWakeup(ctx, w, again); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.PendingWakeups(ctx); len(p) != 1 || p[0] != moved {
		t.Errorf("pending = %+v, want %+v", p, moved)
	}
}

func TestCancelledIsNotExpired(t *testing.T) {
	s, ctx := budgetStore(t)
	for i := range 3 {
		w, err := s.RequestWakeup(ctx, aRequest("session-abc12345", "session", time.Now(), time.Hour, ""))
		if err != nil {
			t.Fatal(err)
		}
		switch i {
		case 0:
			_, err = s.CancelWakeupFor(ctx, w.SessionUUID, w.ID, 1)
		case 1:
			_, err = s.CancelWakeups(ctx, w.SessionUUID, 1)
		case 2:
			_, err = s.CancelWakeups(ctx, "", 1)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	rows, _ := s.RecentWakeups(ctx, 5)
	for _, w := range rows {
		if w.Outcome != WakeupCancelled {
			t.Errorf("outcome = %q", w.Outcome)
		}
	}
	if len(rows) != 3 {
		t.Errorf("%d rows", len(rows))
	}
}

func TestAMergedAccountTakesItsWakeupsAlong(t *testing.T) {
	s, ctx := budgetStore(t)
	id, err := s.ObserveLogin(ctx, "/tmp/work", false, AccountIdentity{AccountUUID: "acc-1"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestWakeup(ctx, aRequest("session-abc12345", "session", time.Now(), time.Hour, "")); err != nil {
		t.Fatal(err)
	}
	// The default dir claims the placeholder row 1, which is this same account.
	if _, err := s.ObserveLogin(ctx, "/tmp/default", true, AccountIdentity{AccountUUID: "acc-1"}, 2); err != nil {
		t.Fatal(err)
	}
	if pending, _ := s.PendingWakeups(ctx); len(pending) != 1 || pending[0].AccountID != id {
		t.Errorf("pending = %+v, want account %d", pending, id)
	}
}

// A database with wakeups from before 0019 keeps every one of them, pending and
// resolved, and they stay promises.
func TestMigration0019_KeepsEveryWakeup(t *testing.T) {
	dir := t.TempDir()
	for _, k := range []string{"HOME", "XDG_DATA_HOME", "LOCALAPPDATA"} {
		t.Setenv(k, dir)
	}
	ctx := context.Background()
	s, err := Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	path := s.Path
	s.Close()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		os.Remove(path + suffix)
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob("migrations/*.sql")
	for _, f := range files {
		v, err := parseMigrationVersion(filepath.Base(f))
		if err != nil || v > 18 {
			continue
		}
		body, _ := os.ReadFile(f)
		if _, err := db.Exec(string(body)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if _, err := db.Exec(`INSERT INTO schema_migrations (version) VALUES (?)`, v); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []struct{ session, bucket, outcome string }{
		{"session-abc12345", "session", ""}, {"session-abc12345", "week", ""},
		{"session-abc12345", "session", "delivered"}, {"session-def67890", "session", "expired"},
	} {
		if _, err := db.Exec(`INSERT INTO session_wakeups (session_uuid, pid, cwd, bucket, reason, armed_ms, due_ms, expire_ms, outcome, note)
			VALUES (?, 7, '/home/dev/myapp', ?, 'why', 10, 20, 30, ?, 'n')`, r.session, r.bucket, r.outcome); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	s, err = Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rows, err := s.RecentWakeups(ctx, 10)
	if err != nil || len(rows) != 4 {
		t.Fatalf("rows = %d, %v; want all 4", len(rows), err)
	}
	for _, r := range rows {
		if r.Asked() || r.AskNote != "" || r.AccountID != 0 || r.Reason != "why" || r.DueMS != 20 || r.PID != 7 || r.Note != "n" {
			t.Errorf("changed: %+v", r)
		}
	}
	if pending, _ := s.PendingWakeups(ctx); len(pending) != 2 {
		t.Errorf("pending = %d, want 2", len(pending))
	}
}

// One recorded before accounts were is the same wakeup, not a second one.
func TestAWakeupWithoutAnAccountIsRefreshedByOneWith(t *testing.T) {
	s, ctx := budgetStore(t)
	now := time.Now()
	old := aWakeup("session-abc12345", "session", now, time.Hour) // account 0
	if _, err := s.ArmWakeup(ctx, old); err != nil {
		t.Fatal(err)
	}
	got, err := s.RequestWakeup(ctx, aRequest("session-abc12345", "session", now, 2*time.Hour, ""))
	if err != nil {
		t.Fatal(err)
	}
	if pending, _ := s.PendingWakeups(ctx); len(pending) != 1 || got.AccountID != 1 || got.Reason != old.Reason {
		t.Errorf("pending = %+v", pending)
	}
}

func TestMergedAccountsKeepTheWakeupThatWasAskedFor(t *testing.T) {
	for _, asked := range []int64{1, 2} {
		s, ctx := budgetStore(t)
		now := time.Now()
		request := aRequest("session-abc12345", "session", now, time.Hour, "go on")
		request.AccountID = asked
		promise := aWakeup("session-abc12345", "session", now, time.Hour)
		promise.AccountID = 3 - asked
		if _, err := s.RequestWakeup(ctx, request); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ArmWakeup(ctx, promise); err != nil {
			t.Fatal(err)
		}
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := mergeAccountTx(ctx, tx, 1, 2); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if p, _ := s.PendingWakeups(ctx); len(p) != 1 || p[0].AskNote != "go on" || p[0].AccountID != 2 {
			t.Errorf("asked on %d: pending = %+v", asked, p)
		}
	}
}

func TestAClaimedWakeupIsNeverClaimedAgain(t *testing.T) {
	s, ctx := budgetStore(t)
	now := time.Now()
	ask := func(note string) SessionWakeup {
		t.Helper()
		w, err := s.RequestWakeup(ctx, aRequest("session-abc12345", "session", now, time.Hour, note))
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	claim := func(w SessionWakeup) int {
		t.Helper()
		got, err := s.ClaimWakeups(ctx, []SessionWakeup{w}, now.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		return len(got)
	}
	w := ask("")
	stale := w
	stale.DueMS--
	if claim(stale) != 0 {
		t.Error("claimed with a deadline it no longer has")
	}
	stale = w
	stale.AskedMS--
	if claim(stale) != 0 {
		t.Error("claimed as it was before it was asked for again")
	}
	if claim(w) != 1 || claim(w) != 0 {
		t.Error("not claimed exactly once")
	}
	// The process died here.
	if p, _ := s.PendingWakeups(ctx); len(p) != 0 {
		t.Errorf("pending = %+v", p)
	}
	if ok, _ := s.CancelWakeupFor(ctx, w.SessionUUID, w.ID, 1); ok {
		t.Error("cancelled after it was claimed")
	}
	// Given back, it waits again.
	if err := s.UnclaimWakeup(ctx, w.ID, "nobody there"); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.PendingWakeups(ctx); len(p) != 1 || p[0].Attempts != 1 || p[0].ResolvedMS != 0 {
		t.Errorf("pending = %+v", p)
	}
	// Unless it was asked for again meanwhile.
	claim(w)
	again := ask("again")
	if err := s.UnclaimWakeup(ctx, w.ID, "nobody there"); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.PendingWakeups(ctx); len(p) != 1 || p[0].ID != again.ID {
		t.Errorf("pending = %+v", p)
	}
	// What is settled stays so.
	claim(again)
	if err := s.SettleWakeup(ctx, again.ID, WakeupDelivered, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.UnclaimWakeup(ctx, again.ID, "x"); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.PendingWakeups(ctx); len(p) != 0 {
		t.Errorf("pending = %+v", p)
	}
}
