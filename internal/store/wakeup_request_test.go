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
// request to the wrong meter.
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
	if len(pending) != 1 || pending[0].DueMS != request.DueMS || pending[0].AccountID != 2 || pending[0].Reason != "" {
		t.Errorf("pending = %+v", pending)
	}

	// The other way round the request wins, and the warning about the other
	// account's window is not its reason.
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

func TestAHeldWakeupKeepsItsGraceAfterTheHold(t *testing.T) {
	s, ctx := budgetStore(t)
	now := time.Now()
	w, err := s.RequestWakeup(ctx, aRequest("session-abc12345", BucketTime, now, 0, ""))
	if err != nil {
		t.Fatal(err)
	}
	until := now.Add(72 * time.Hour).UnixMilli()
	for range 3 { // every pass while it is held
		if err := s.HoldWakeup(ctx, w.ID, until, "held"); err != nil {
			t.Fatal(err)
		}
	}
	pending, _ := s.PendingWakeups(ctx)
	if want := until + (24 * time.Hour).Milliseconds(); len(pending) != 1 || pending[0].ExpireMS != want || pending[0].DueMS != w.DueMS {
		t.Errorf("pending = %+v, want expiry %d", pending, want)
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
