package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	ccsock "github.com/PeterSR/claude-code-socket-transport"
	"github.com/spf13/cobra"

	"github.com/PeterSR/claude-code-bloodhound/internal/config"
	"github.com/PeterSR/claude-code-bloodhound/internal/store"
)

func TestWakeupsRequestIsForTheSessionOfTheShell(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, k := range []string{"XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR"} {
		t.Setenv(k, filepath.Join(home, k))
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	dir := filepath.Join(home, ".claude-work")
	if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.ClaudeDirs = []string{dir}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	tok, err := ccsock.ProcessStartToken(os.Getpid())
	if err != nil {
		t.Skip(err)
	}
	sock := filepath.Join(home, "session.sock")
	b, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "sessionId": "session-abc12345", "messagingSocketPath": sock, "procStart": tok})
	if err := os.WriteFile(filepath.Join(dir, "sessions", strconv.Itoa(os.Getpid())+".json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(words ...string) (string, string, error) {
		var out, errOut bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		err := runWakeupsRequest(cmd, words)
		return out.String(), errOut.String(), err
	}

	t.Setenv("CLAUDE_CODE_MESSAGING_SOCKET", "")
	if _, _, err := run("wake", "me", "in", "2h"); err == nil {
		t.Error("accepted from a shell that belongs to no session")
	}
	t.Setenv("CLAUDE_CODE_MESSAGING_SOCKET", sock)
	out, warn, err := run("wake", "me", "in", "2h:", "look", "again")
	if err != nil || !strings.Contains(out, "Noted") || !strings.Contains(warn, "daemon does not answer") {
		t.Errorf("out %q, warning %q, err %v", out, warn, err)
	}
	if out, _, err := run("nonsense"); err == nil || !strings.HasPrefix(out, "Not understood") {
		t.Errorf("out %q, err %v", out, err)
	}
	s, err := store.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p, err := s.PendingWakeups(context.Background())
	if err != nil || len(p) != 1 || p[0].SessionUUID != "session-abc12345" {
		t.Errorf("pending = %+v, %v", p, err)
	}
}
