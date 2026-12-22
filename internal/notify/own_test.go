package notify

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/PeterSR/claude-code-socket-transport/shim"

	"github.com/PeterSR/claude-code-bloodhound/internal/config"
)

// Bloodhound must not find itself when it looks for sessions to write to, and
// must still see other tools' agents and a session that took its name.
func TestSessionsLeavesOutOurOwnAgentOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "c"))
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
	for pid, rec := range map[int]map[string]any{
		101: {"name": FromName, shim.Marker: true},
		102: {"name": "other-bot", shim.Marker: true},
		103: {"name": FromName},
	} {
		rec["pid"], rec["sessionId"] = pid, "session-"+strconv.Itoa(pid)
		b, _ := json.Marshal(rec)
		if err := os.WriteFile(filepath.Join(dir, "sessions", strconv.Itoa(pid)+".json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	list, err := Sessions()
	if err != nil {
		t.Fatal(err)
	}
	got := map[int]bool{}
	for _, s := range list {
		got[s.PID] = true
	}
	if len(got) != 2 || !got[102] || !got[103] {
		t.Errorf("sessions = %v, want 102 and 103", got)
	}
}
