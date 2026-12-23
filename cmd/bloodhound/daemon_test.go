package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/PeterSR/claude-code-bloodhound/internal/config"
	"github.com/PeterSR/claude-code-bloodhound/internal/store"
	"github.com/PeterSR/claude-code-bloodhound/internal/usage"
)

// A config that cannot be read must not send the daemon to ~/.claude, which can
// be another account's by now.
func TestClaudeDirs_KeepsTheLastListThatWorked(t *testing.T) {
	home := t.TempDir()
	for _, k := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME"} {
		t.Setenv(k, home)
	}
	path, err := config.Path()
	if err != nil {
		t.Fatal(err)
	}
	breakConfig := func() {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`{"claude_dirs": [`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var c claudeDirs
	breakConfig()
	if got := c.current(io.Discard); len(got) != 0 {
		t.Errorf("before any list worked: %v", got)
	}
	want := []string{filepath.Join(home, "one"), filepath.Join(home, "two")}
	if err := config.Save(config.Config{ClaudeDirs: want}); err != nil {
		t.Fatal(err)
	}
	if got := c.current(io.Discard); !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	breakConfig()
	var log strings.Builder
	for range 3 {
		if got := c.current(&log); !slices.Equal(got, want) {
			t.Errorf("after the config broke: %v, want %v", got, want)
		}
	}
	if n := strings.Count(log.String(), "\n"); n != 1 {
		t.Errorf("logged %d times: %s", n, log.String())
	}
}

func awayStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	home := t.TempDir()
	for _, k := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
		t.Setenv(k, home)
	}
	s, err := store.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, home
}

// A dir that is missing is said once, and again only after it was back.
func TestRunPollDue_SaysAMissingDirOnce(t *testing.T) {
	s, home := awayStore(t)
	dir := filepath.Join(home, "gone")
	if err := config.Save(config.Config{ClaudeDirs: []string{dir}}); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	poll := func(want int) {
		t.Helper()
		for range 3 {
			runPollDue(context.Background(), config.Config{UsageSource: "api"}, s, &log, usage.NewCadence(0))
		}
		if n := strings.Count(log.String(), "\n"); n != want {
			t.Errorf("%d lines, want %d:\n%s", n, want, log.String())
		}
	}
	poll(1)
	if err := os.MkdirAll(filepath.Join(dir, "projects"), 0o700); err != nil { // no login, so nothing is polled
		t.Fatal(err)
	}
	poll(1)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	poll(2)
}

// ~/.claude and the dir it leads to are one account, so one that is away is named once.
func TestDoctorAccounts_NamesAnUnavailableOneOnce(t *testing.T) {
	s, home := awayStore(t)
	work := filepath.Join(home, ".claude-work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{filepath.Join(work, ".claude.json"), filepath.Join(home, ".claude.json")} {
		if err := os.WriteFile(f, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(work, filepath.Join(home, ".claude")); err != nil {
		t.Skip(err)
	}
	if err := os.Chmod(work, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(work, 0o700)
	if _, err := os.ReadDir(work); err == nil {
		t.Skip("this user can read everything")
	}
	var out strings.Builder
	var rep doctorReport
	doctorAccounts(context.Background(), &out, s, &rep)
	if strings.Count(out.String(), "  dir ") != 1 || !strings.Contains(out.String(), "cannot be read now") || len(rep.ClaudeDirs) != 1 || rep.ClaudeDirs[0].Error == "" {
		t.Errorf("%s\n%+v", out.String(), rep.ClaudeDirs)
	}
}
