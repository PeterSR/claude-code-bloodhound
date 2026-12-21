package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func testHome(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses links")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	for _, k := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "CLAUDE_CONFIG_DIR"} {
		t.Setenv(k, "")
	}
	return home
}

func mkdir(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func link(t *testing.T, target, name string) {
	t.Helper()
	_ = os.Remove(name)
	if err := os.Symlink(target, name); err != nil {
		t.Fatal(err)
	}
}

func dirs(t *testing.T, claudeDirs ...string) []string {
	t.Helper()
	got, err := ClaudeConfigDirs(Config{ClaudeDirs: claudeDirs})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestClaudeConfigDirs_Switched(t *testing.T) {
	home := testHome(t)
	homes := filepath.Join(home, ".local", "share", "claude-code-multi-account", "homes")
	work := mkdir(t, filepath.Join(homes, "h.0123456789ab"))
	personal := mkdir(t, filepath.Join(homes, "h.ba9876543210"))
	def := filepath.Join(home, ".claude")
	link(t, work, filepath.Join(home, ".claude-work"))
	link(t, personal, filepath.Join(home, ".claude-personal"))

	for _, active := range []string{work, personal} {
		link(t, active, def)
		link(t, filepath.Join(active, ".claude.json"), def+".json")

		found := dirs(t)
		if len(found) != 2 || ClaudeDirKey(found[0]) != active {
			t.Errorf("found, active first: %v (active %s)", found, active)
		}
		// ~/.claude is read at its target and counts once
		if got := dirs(t, "~/.claude", "~/.claude-work", "~/.claude-personal"); len(got) != 2 || got[0] != active {
			t.Errorf("listed: %v", got)
		}
		if got := dirs(t, "~/.claude-work", "~/.claude-personal"); ClaudeDirKey(got[0]) != work || ClaudeDirKey(got[1]) != personal {
			t.Errorf("a switch changes nothing for the names: %v", got)
		}
	}
	if err := Save(Config{ClaudeDirs: []string{"~/.claude-work"}}); err != nil {
		t.Fatal(err)
	}
	if got, err := ClaudeProjectsDirs(); err != nil || !slices.Equal(got, []string{filepath.Join(work, "projects")}) {
		t.Errorf("projects dirs: %v %v", got, err)
	}
}

// A ~/.claude that is a link on its own still has its state file beside it.
func TestClaudeConfigDirs_LinkedDotfiles(t *testing.T) {
	home := testHome(t)
	real := mkdir(t, filepath.Join(home, "dotfiles", "claude"))
	def := filepath.Join(home, ".claude")
	link(t, real, def)
	if err := os.WriteFile(def+".json", []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, list := range [][]string{nil, {"~/.claude"}, {real, "~/.claude"}} {
		if got := dirs(t, list...); !slices.Equal(got, []string{def}) {
			t.Errorf("%v: %v", list, got)
		}
	}
	if ClaudeDirKey(def) != real {
		t.Errorf("key: %s", ClaudeDirKey(def))
	}
}

func TestClaudeConfigDirs_Ordinary(t *testing.T) {
	home := testHome(t)
	def := filepath.Join(home, ".claude")
	if got := dirs(t); !slices.Equal(got, []string{def}) {
		t.Errorf("before Claude Code has run: %v", got)
	}
	mkdir(t, def)
	work := mkdir(t, filepath.Join(home, ".claude-work"))
	if got := dirs(t); !slices.Equal(got, []string{def, work}) {
		t.Errorf("found: %v", got)
	}
	if got := dirs(t, " ", "~/.claude/", def); !slices.Equal(got, []string{def}) {
		t.Errorf("listed: %v", got)
	}
	if ClaudeDirKey(def) != def || ClaudeDirKey(filepath.Join(home, "gone")) != filepath.Join(home, "gone") {
		t.Error("keys of plain dirs are the paths themselves")
	}
}

func TestClaudeDirKey_WindowsJunction(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("junctions exist on Windows only")
	}
	dir := t.TempDir()
	real := mkdir(t, filepath.Join(dir, "home"))
	name := filepath.Join(dir, ".claude-work")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", name, real).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got, want := ClaudeDirKey(name), ClaudeDirKey(real); got != want {
		t.Errorf("key %s, want %s", got, want)
	}
}
