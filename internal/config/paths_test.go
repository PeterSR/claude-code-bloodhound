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

func TestClaudeConfigDirs_WhatCounts(t *testing.T) {
	home := testHome(t)
	def := filepath.Join(home, ".claude")
	// Another tool's directory, and a machine that has never used ~/.claude.
	if err := os.MkdirAll(filepath.Join(home, ".claude-mem", "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	work := mkdir(t, filepath.Join(home, ".claude-work"))
	if got := dirs(t); !slices.Equal(got, []string{work}) {
		t.Errorf("only work is used: %v", got)
	}
	// One without a name counts, and which account this process was started on
	// does not.
	client := mkdir(t, filepath.Join(home, ".claude-clientA"))
	mkdir(t, def)
	t.Setenv("CLAUDE_CONFIG_DIR", mkdir(t, filepath.Join(home, "elsewhere")))
	if got := dirs(t); !slices.Equal(got, []string{def, work, client}) {
		t.Errorf("all: %v", got)
	}
}

// While ~/.claude cannot be read it keeps the first place, and the others stay.
func TestClaudeConfigDirs_Unavailable(t *testing.T) {
	home := testHome(t)
	def := filepath.Join(home, ".claude")
	link(t, filepath.Join(home, "drive", "claude"), def)
	link(t, filepath.Join(home, "drive", "old"), filepath.Join(home, ".claude-old"))
	work := mkdir(t, filepath.Join(home, ".claude-work"))
	if got := dirs(t); !slices.Equal(got, []string{def, work}) {
		t.Errorf("found: %v", got)
	}
	gone, err := UnavailableClaudeDirs(Config{})
	if err != nil || len(gone) != 2 || gone[def] == "" || gone[filepath.Join(home, ".claude-old")] == "" {
		t.Errorf("unavailable: %v %v", gone, err)
	}
	before := ClaudeDirKey(def)
	mkdir(t, filepath.Join(home, "drive", "claude"))
	if got := ClaudeDirKey(def); got != before {
		t.Errorf("the key was %s and is %s now that the drive is there", before, got)
	}
}

// The link of a deleted account is told apart from one to a drive that is not
// mounted. ~/.claude keeps the first place in both cases.
func TestClaudeConfigDirs_Deleted(t *testing.T) {
	home := testHome(t)
	def, usb := filepath.Join(home, ".claude"), filepath.Join(home, ".claude-usb")
	link(t, filepath.Join(home, "deleted"), def)
	link(t, filepath.Join(home, "drive", "x", "claude"), usb)
	work := mkdir(t, filepath.Join(home, ".claude-work"))
	if got := dirs(t); !slices.Equal(got, []string{def, work}) {
		t.Errorf("found: %v", got)
	}
	away, err := UnavailableClaudeDirs(Config{})
	if err != nil || len(away) != 2 || away[def] != ClaudeDirGone || away[usb] == ClaudeDirGone {
		t.Errorf("unavailable: %v %v", away, err)
	}
}

func TestSessionConfigDir(t *testing.T) {
	home := testHome(t)
	work, personal := mkdir(t, filepath.Join(home, ".claude-work")), mkdir(t, filepath.Join(home, ".claude-personal"))
	def := filepath.Join(home, ".claude")
	t.Setenv("CLAUDE_CONFIG_DIR", work) // where this process runs says nothing about the session
	for _, active := range []string{personal, work} {
		link(t, active, def)
		link(t, filepath.Join(active, ".claude.json"), def+".json")
		for transcript, want := range map[string]string{
			filepath.Join(personal, "projects", "-x", "new.jsonl"):          personal,
			filepath.Join(def, "projects", "-x", "new.jsonl"):               active,
			filepath.Join(home, "elsewhere", "projects", "-x", "new.jsonl"): filepath.Join(home, "elsewhere"),
			filepath.Join(home, "notes.txt"):                                "",
			"":                                                              "",
			filepath.Join(".claude-work", "projects", "-x", "relative.jsonl"): "",
		} {
			if got := ClaudeDirKey(SessionConfigDir(transcript)); got != want {
				t.Errorf("%s active, %s: %q, want %q", active, transcript, got, want)
			}
		}
	}
}

func TestClaudeConfigDirs_HomeCannotBeListed(t *testing.T) {
	home := testHome(t)
	mkdir(t, filepath.Join(home, ".claude"))
	mkdir(t, filepath.Join(home, ".claude-work"))
	if err := os.Chmod(home, 0o300); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(home, 0o700)
	if _, err := os.ReadDir(home); err == nil {
		t.Skip("this user can read everything")
	}
	if got, err := ClaudeConfigDirs(Config{}); err == nil {
		t.Errorf("no error, but %v", got)
	}
}

// A dir that ~/.claude leads to and that was only ever used as ~/.claude has its
// login beside that. With a state file of its own it is read by its own path.
func TestClaudeStateFile_LinkedByHand(t *testing.T) {
	home := testHome(t)
	def, work := filepath.Join(home, ".claude"), filepath.Join(home, ".claude-work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	link(t, work, def)
	if err := os.WriteFile(def+".json", []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	inherited := []string{"A=b", "CLAUDE_CONFIG_DIR=/x", "CLAUDE_CODE_MULTI_ACCOUNT=x", "CLAUDE_SECURESTORAGE_CONFIG_DIR=/x"}
	if got := ClaudeStateFile(work); got != def+".json" {
		t.Errorf("state file: %s", got)
	}
	if got := ClaudeEnv(inherited, work); !slices.Equal(got, []string{"A=b"}) {
		t.Errorf("env: %v", got)
	}
	mkdir(t, work)
	if got := ClaudeStateFile(work); got != filepath.Join(work, ".claude.json") {
		t.Errorf("own state file: %s", got)
	}
	if got := ClaudeEnv(inherited, work); !slices.Equal(got, []string{"A=b", "CLAUDE_CONFIG_DIR=" + work}) {
		t.Errorf("own env: %v", got)
	}
	for _, d := range []string{"", def} {
		if got := ClaudeEnv(inherited, d); !slices.Equal(got, []string{"A=b"}) {
			t.Errorf("env of %q: %v", d, got)
		}
	}
}
