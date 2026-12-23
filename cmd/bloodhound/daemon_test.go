package main

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/PeterSR/claude-code-bloodhound/internal/config"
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
