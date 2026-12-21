package store

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

// adoptFixture has a dir with ~/.claude and ~/.claude-work as links to it.
func adoptFixture(t *testing.T) (s *Store, home, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses links")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t)
	t.Setenv("HOME", home)
	dir = filepath.Join(home, "homes", "one")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".claude", ".claude-work"} {
		if err := os.Symlink(dir, filepath.Join(home, name)); err != nil {
			t.Fatal(err)
		}
	}
	return s, home, dir
}

func addLogin(t *testing.T, s *Store, dir string, fromMS, account int64) {
	t.Helper()
	if _, err := s.DB.Exec(`INSERT INTO account_logins (config_dir, from_ms, account_id) VALUES (?, ?, ?)`, dir, fromMS, account); err != nil {
		t.Fatal(err)
	}
}

func observe(t *testing.T, s *Store, dir, uuid string, now int64) int64 {
	t.Helper()
	id, err := s.ObserveLogin(context.Background(), dir, false, identity(uuid), now)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func history(t *testing.T, s *Store, dir string) (out [][2]int64) {
	t.Helper()
	logins, err := s.LoginsFor(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range logins {
		out = append(out, [2]int64{l.FromMS, l.AccountID})
	}
	return out
}

func TestObserveLogin_AdoptsHistoryOfOtherPaths(t *testing.T) {
	s, home, dir := adoptFixture(t)
	// two accounts that exist already
	a := observe(t, s, filepath.Join(home, "x"), "aaa", 1)
	b := observe(t, s, filepath.Join(home, "y"), "bbb", 1)
	def, work, gone := filepath.Join(home, ".claude"), filepath.Join(home, ".claude-work"), filepath.Join(home, ".claude-gone")
	addLogin(t, s, def, 0, a)
	addLogin(t, s, def, 100, b)
	addLogin(t, s, def, 200, a)
	addLogin(t, s, work, 0, a)
	addLogin(t, s, gone, 0, b)

	if id := observe(t, s, dir, "aaa", 300); id != a {
		t.Fatalf("account %d, want %d", id, a)
	}
	if got, want := history(t, s, dir), [][2]int64{{0, a}, {100, b}, {200, a}}; !reflect.DeepEqual(got, want) {
		t.Errorf("history %v, want %v", got, want)
	}
	// a transcript from the middle interval keeps its account
	logins, _ := s.LoginsFor(context.Background(), dir)
	if got := ResolveAccount(logins, 150); got != b {
		t.Errorf("account at 150: %d, want %d", got, b)
	}
	if history(t, s, def) != nil || history(t, s, work) != nil {
		t.Error("the old paths still have history")
	}
	if len(history(t, s, gone)) != 1 {
		t.Error("a path that leads nowhere lost its history")
	}
	// once is enough: later rows under a name are not taken over again
	addLogin(t, s, work, 0, b)
	observe(t, s, dir, "aaa", 400)
	if got := history(t, s, dir); len(got) != 3 {
		t.Errorf("adopted twice: %v", got)
	}
}

// ~/.claude was switched to this dir after its history was written, so the
// history belongs to the dir it led to before.
func TestObserveLogin_LeavesHistoryOfAnotherAccount(t *testing.T) {
	s, home, dir := adoptFixture(t)
	a := observe(t, s, filepath.Join(home, "x"), "aaa", 1)
	b := observe(t, s, filepath.Join(home, "y"), "bbb", 1)
	addLogin(t, s, filepath.Join(home, ".claude"), 0, a)
	addLogin(t, s, filepath.Join(home, ".claude-work"), 0, b)
	observe(t, s, dir, "bbb", 300)
	if got, want := history(t, s, dir), [][2]int64{{0, b}}; !reflect.DeepEqual(got, want) {
		t.Errorf("history %v, want %v", got, want)
	}
	if len(history(t, s, filepath.Join(home, ".claude"))) != 1 {
		t.Error("the other account's history is gone")
	}
}

func TestObserveLogin_RenamesAccountsWithoutLogin(t *testing.T) {
	s, home, dir := adoptFixture(t)
	work := filepath.Join(home, ".claude-work")
	ctx := context.Background()
	old, err := s.ObserveLogin(ctx, work, false, AccountIdentity{AccountUUID: "dir:" + work}, 1)
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.ObserveLogin(ctx, dir, false, AccountIdentity{AccountUUID: "dir:" + dir}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if id != old {
		t.Errorf("a second account %d was made for %d", id, old)
	}
	if got := history(t, s, dir); len(got) != 1 || got[0][1] != old {
		t.Errorf("history %v", got)
	}
}

func TestAccountForSessionIn(t *testing.T) {
	s, home, dir := adoptFixture(t)
	ctx := context.Background()
	other := filepath.Join(home, "other")
	first := observe(t, s, dir, "aaa", 1)
	second := observe(t, s, other, "bbb", 1)
	if err := s.SetPrimaryAccount(ctx, first); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		dir  string
		want int64
	}{{dir, first}, {other, second}, {filepath.Join(home, "unknown"), first}} {
		if got, err := s.AccountForSessionIn(ctx, "not-ingested", c.dir); err != nil || got != c.want {
			t.Errorf("%s: account %d (%v), want %d", c.dir, got, err, c.want)
		}
	}
}
