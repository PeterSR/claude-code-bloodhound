//go:build !windows

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PeterSR/claude-code-bloodhound/internal/config"
	"github.com/PeterSR/claude-code-bloodhound/internal/inbox"
	"github.com/PeterSR/claude-code-bloodhound/internal/store"
)

// The test binary is also the agent process the inbox starts.
func TestMain(m *testing.M) {
	if handled, err := inbox.RunShim(os.Args[1:]); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// session_inbox decides whether sessions see the agent, also while the daemon
// runs.
func TestTheInboxFollowsItsSetting(t *testing.T) {
	home, err := os.MkdirTemp("", "bhd") // short, for the sockets
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)
	for _, k := range []string{"XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR"} {
		dir := filepath.Join(home, strings.ToLower(k[4:]))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(k, dir)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	dir := filepath.Join(home, ".claude-work")
	if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	set := func(on bool) {
		t.Helper()
		cfg := config.Default()
		cfg.ClaudeDirs = []string{dir}
		cfg.SessionInbox = on
		if err := config.Save(cfg); err != nil {
			t.Fatal(err)
		}
	}
	entries := func() int {
		files, _ := filepath.Glob(filepath.Join(dir, "sessions", "*.json"))
		return len(files)
	}
	wait := func(what string, n int) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); entries() != n; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: %d entries, want %d", what, entries(), n)
			}
		}
	}

	prev := inboxTick
	inboxTick = 50 * time.Millisecond
	t.Cleanup(func() { inboxTick = prev })
	set(false)
	s, err := store.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runInbox(ctx, &inbox.Service{Store: s, Log: io.Discard}, io.Discard)
	}()
	defer func() { stop(); <-done }()

	time.Sleep(10 * inboxTick)
	if n := entries(); n != 0 {
		t.Fatalf("shown although it is off: %d entries", n)
	}
	set(true)
	wait("on", 1)
	set(false)
	wait("off again", 0)
	set(true)
	wait("on again", 1)
	stop()
	<-done
	if n := entries(); n != 0 {
		t.Errorf("%d entries left after stopping", n)
	}
}
