// Package config resolves per-OS paths and loads/saves the JSON config file.
package config

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	multiaccount "github.com/PeterSR/claude-code-multi-account-spec/go"
)

const appName = "bloodhound"

// DataDir returns the directory where bloodhound stores its database and other
// persistent data. Created lazily by callers that need it.
//
// Linux:   $XDG_DATA_HOME/bloodhound  (defaults to $HOME/.local/share/bloodhound)
// macOS:   $HOME/Library/Application Support/bloodhound
// Windows: %LOCALAPPDATA%\bloodhound
func DataDir() (string, error) {
	switch runtime.GOOS {
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "Library", "Application Support", appName), nil
	case "windows":
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			base = filepath.Join(home, "AppData", "Local")
		}
		return filepath.Join(base, appName), nil
	default:
		// Linux + BSDs: XDG-style.
		base := os.Getenv("XDG_DATA_HOME")
		if base == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			base = filepath.Join(home, ".local", "share")
		}
		return filepath.Join(base, appName), nil
	}
}

// ConfigDir returns the directory where bloodhound stores its config file.
// Uses os.UserConfigDir, which already implements XDG / Apple / Windows
// conventions.
func ConfigDir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, appName), nil
}

// CacheDir returns the directory where bloodhound stores transient files
// (e.g. logs, scratch parses). Currently unused but reserved.
func CacheDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, appName), nil
}

// StateDir returns the directory where bloodhound stores derived state
// (e.g. learned /usage extractors and snapshots). XDG defines a "state"
// directory distinct from data and config; on platforms that don't have
// the concept we fall back to DataDir.
//
// Linux:   $XDG_STATE_HOME/bloodhound  (defaults to $HOME/.local/state/bloodhound)
// macOS:   $HOME/Library/Application Support/bloodhound  (no separate state convention)
// Windows: %LOCALAPPDATA%\bloodhound                      (no separate state convention)
func StateDir() (string, error) {
	switch runtime.GOOS {
	case "darwin", "windows":
		return DataDir()
	default:
		base := os.Getenv("XDG_STATE_HOME")
		if base == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			base = filepath.Join(home, ".local", "state")
		}
		return filepath.Join(base, appName), nil
	}
}

// DefaultClaudeDir is Claude Code's config dir when CLAUDE_CONFIG_DIR is
// unset: ~/.claude.
func DefaultClaudeDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude"), nil
}

// ErrNoClaudeDirs is returned when claude_dirs is not set and no Claude Code
// config dir was found.
var ErrNoClaudeDirs = errors.New("no Claude Code config dir found")

// ClaudeConfigDirs returns the config dirs to watch, each once, by the path to
// read them at. With claude_dirs set it is those, in that order. Otherwise it
// is every Claude Code account on the machine, with the one ~/.claude leads to
// first, because the first dir is the primary one. See ClaudeDirKey for the
// name to store anything under.
func ClaudeConfigDirs(cfg Config) ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, d := range cfg.ClaudeDirs {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		if d == "~" {
			d = home
		} else if strings.HasPrefix(d, "~/") {
			d = filepath.Join(home, d[2:])
		}
		if d, err = filepath.Abs(d); err != nil {
			return nil, err
		}
		dirs = append(dirs, d)
	}
	if len(dirs) == 0 {
		if dirs, err = discoverClaudeDirs(); err != nil {
			return nil, err
		}
	}

	seen := map[string]int{}
	var out []string
	for _, d := range dirs {
		key := ClaudeDirKey(d)
		if i, ok := seen[key]; ok {
			// ~/.claude keeps its state file elsewhere, so of two names for
			// one dir it is the one to read it at.
			if IsDefaultClaudeDir(d) {
				out[i] = ClaudeDirAddress(d)
			}
			continue
		}
		seen[key] = len(out)
		out = append(out, ClaudeDirAddress(d))
	}
	return out, nil
}

// claudeInputs is this machine as the claude-code-multi-account library sees it.
// Which account this process was started on, and with which key, says nothing
// about the sessions that are watched, so that is left out.
func claudeInputs() (multiaccount.Inputs, error) {
	in, err := multiaccount.FromProcess()
	if err != nil {
		return in, fmt.Errorf("find Claude Code accounts: %w", err)
	}
	maps.DeleteFunc(in.Env, func(k, _ string) bool {
		return strings.HasPrefix(k, "CLAUDE_") || strings.HasPrefix(k, "ANTHROPIC_")
	})
	return in, nil
}

// detectClaude finds the machine's accounts. Its result is nil when Claude Code
// has not been used here. A home directory that cannot be listed is an error,
// because every account but ~/.claude would be missing.
func detectClaude() (*multiaccount.Detected, error) {
	in, err := claudeInputs()
	if err != nil {
		return nil, err
	}
	found, err := multiaccount.Detect(in, multiaccount.DetectOptions{NoLogins: true})
	var known *multiaccount.Error
	if errors.As(err, &known) && known.Code == multiaccount.CodeClaudeNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find Claude Code accounts: %w", err)
	}
	for _, w := range found.Warnings {
		// Without the homes directory only homes that have no name are missing.
		if w.Code == multiaccount.WarnListingFailed && filepath.Base(w.Path) != "homes" {
			return nil, fmt.Errorf("find Claude Code accounts: %s: %s", w.Path, w.Message)
		}
	}
	return found, nil
}

// discoverClaudeDirs finds the machine's accounts as the
// claude-code-multi-account spec describes them.
func discoverClaudeDirs() ([]string, error) {
	def, err := DefaultClaudeDir()
	if err != nil {
		return nil, err
	}
	found, err := detectClaude()
	if err != nil {
		return nil, err
	}
	if found == nil {
		return []string{def}, nil // where Claude Code will be
	}
	key := ClaudeDirKey(def)
	var first, rest []string
	for _, a := range found.Accounts {
		if a.Key == key {
			first = append(first, a.ConfigDir)
		} else {
			rest = append(rest, a.ConfigDir)
		}
	}
	// One that cannot be read now is left out until it can. ~/.claude keeps its
	// place, or another account would be the primary one meanwhile. That goes for
	// one that is gone too: its dir can be back, and what is recorded about it stays.
	for _, a := range found.Unavailable {
		if len(first) == 0 && a.Key == key {
			first = append(first, a.ConfigDir)
		}
	}
	dirs := append(first, rest...)
	if len(dirs) == 0 {
		return nil, ErrNoClaudeDirs
	}
	return dirs, nil
}

// ClaudeDirGone is the reason of UnavailableClaudeDirs for a link that leads to
// nothing, where the dir it led to would be seen. It was deleted or moved.
const ClaudeDirGone = multiaccount.StateGone

// UnavailableClaudeDirs returns the accounts that are there but cannot be read
// now, each with the reason, unless claude_dirs says what to watch.
func UnavailableClaudeDirs(cfg Config) (map[string]string, error) {
	if slices.ContainsFunc(cfg.ClaudeDirs, func(d string) bool { return strings.TrimSpace(d) != "" }) {
		return nil, nil
	}
	found, err := detectClaude()
	if err != nil || found == nil {
		return nil, err
	}
	out := map[string]string{}
	for _, a := range found.Unavailable {
		out[a.ConfigDir] = a.State
	}
	return out, nil
}

// ClaudeDirKey is the name to store something about a config dir under: its
// real path. ~/.claude and ~/.claude-<name> can be links that are switched or
// renamed, and the files behind them must not change owner when that happens.
// A dir that is not there now, on a drive for example, keeps its key.
func ClaudeDirKey(dir string) string {
	if dir == "" {
		return ""
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return filepath.Clean(dir)
	}
	key, err := multiaccount.ConfigDirKey(multiaccount.Inputs{Platform: claudePlatform(), FS: multiaccount.OSFS{}}, abs)
	if err != nil {
		return abs
	}
	return key
}

func claudePlatform() string {
	switch runtime.GOOS {
	case "darwin":
		return multiaccount.PlatformDarwin
	case "windows":
		return multiaccount.PlatformWin32
	}
	return multiaccount.PlatformLinux
}

// SessionConfigDir is the config dir that a Claude Code session uses, by the path
// of its transcript, which Claude Code gives to status lines and hooks. The file
// need not exist yet. Empty when the path does not say.
func SessionConfigDir(transcript string) string {
	if !filepath.IsAbs(transcript) {
		return ""
	}
	in, err := claudeInputs()
	if err != nil {
		return ""
	}
	a, err := multiaccount.AccountOfFile(in, transcript, multiaccount.AccountOfFileOptions{NoLogins: true})
	if err != nil || a == nil {
		return ""
	}
	return a.ConfigDir
}

// ClaudeStateFile is where Claude Code keeps a config dir's global state. For
// ~/.claude that is ~/.claude.json, beside the dir rather than in it, and for
// any other dir it is inside. A dir without one that ~/.claude leads to has been
// used as ~/.claude only, so its state is beside that too.
func ClaudeStateFile(dir string) string {
	file, _ := claudeState(dir)
	return file
}

// claudeState also says whether Claude Code uses dir as ~/.claude.
func claudeState(dir string) (file string, asDefault bool) {
	if IsDefaultClaudeDir(dir) {
		return filepath.Clean(dir) + ".json", true
	}
	own := filepath.Join(dir, ".claude.json")
	if _, err := os.Lstat(own); !errors.Is(err, os.ErrNotExist) {
		return own, false
	}
	in, err := claudeInputs()
	if err != nil {
		return own, false
	}
	a, err := multiaccount.AccountAt(in, dir, multiaccount.DetectOptions{NoLogins: true})
	if err != nil {
		return own, false
	}
	_, byPath := a.LaunchEnv.Set[multiaccount.EnvConfigDir]
	return a.GlobalConfig, !byPath
}

// ClaudeEnv is env for a claude that is to run on dir's account. What this
// process inherited about accounts is dropped first, so that the default dir
// really is the default. Empty means the default dir.
func ClaudeEnv(env []string, dir string) []string {
	change := multiaccount.EnvDelta{
		Set: map[string]string{},
		Unset: []string{multiaccount.EnvConfigDir, multiaccount.EnvMultiAccount, multiaccount.EnvSource,
			multiaccount.EnvSecureStorageConfigDir},
	}
	if dir != "" {
		if _, asDefault := claudeState(dir); !asDefault {
			change.Set[multiaccount.EnvConfigDir] = dir
		}
	}
	return multiaccount.ApplyEnv(claudePlatform(), env, change)
}

// LoginReplacedBy names what in the settings of a config dir makes its sessions
// use something else than the login of the dir, such as an API key. It cannot
// see what a single session was started with.
func LoginReplacedBy(dir string) ([]string, error) {
	in, err := claudeInputs()
	if err != nil {
		return nil, err
	}
	a, err := multiaccount.AccountAt(in, dir, multiaccount.DetectOptions{})
	if err != nil {
		return nil, err
	}
	return a.OverriddenBy, nil
}

// ClaudeDirAddress is the path to read a config dir at. That is dir itself,
// except for a ~/.claude that is switched between accounts: the link can move
// between two reads, so its target is used.
func ClaudeDirAddress(dir string) string {
	if IsDefaultClaudeDir(dir) && defaultDirIsSwitched(dir) {
		return ClaudeDirKey(dir)
	}
	return dir
}

// defaultDirIsSwitched reports whether both ~/.claude and ~/.claude.json are
// links into one account's dir. A ~/.claude that is a link on its own, into
// dotfiles for example, still has its state file at ~/.claude.json.
func defaultDirIsSwitched(def string) bool {
	if _, err := os.Readlink(def); err != nil {
		return false
	}
	target, err := os.Readlink(def + ".json")
	if err != nil {
		return false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(def), target)
	}
	return filepath.Base(target) == ".claude.json" && ClaudeDirKey(filepath.Dir(target)) == ClaudeDirKey(def)
}

// IsDefaultClaudeDir reports whether dir is ~/.claude, the dir Claude Code
// uses with CLAUDE_CONFIG_DIR unset. That dir keeps its state file one level
// up, at ~/.claude.json, and needs no env var to address.
func IsDefaultClaudeDir(dir string) bool {
	d, err := DefaultClaudeDir()
	return err == nil && filepath.Clean(dir) == d
}

// ProjectsDirKey is ClaudeDirKey for a path given as <config dir>/projects.
func ProjectsDirKey(projectsDir string) string {
	p := filepath.Clean(projectsDir)
	return filepath.Join(ClaudeDirKey(filepath.Dir(p)), filepath.Base(p))
}

// ClaudeProjectsDirs returns where the watched config dirs keep their session
// transcripts, in the spelling ingest stores them under.
func ClaudeProjectsDirs() ([]string, error) {
	cfg, err := Load()
	if err != nil {
		return nil, err
	}
	dirs, err := ClaudeConfigDirs(cfg)
	if err != nil {
		return nil, err
	}
	for i, d := range dirs {
		dirs[i] = ProjectsDirKey(filepath.Join(d, "projects"))
	}
	return dirs, nil
}

// EnsureDir creates dir (and any parents) with sensible permissions.
func EnsureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	return nil
}

// DaemonLogPath returns the default file path for daemon stdout/stderr,
// living under the state directory because logs are persistent state but
// not load-bearing. Override via the daemon's --log-file flag.
//
// Linux:   $XDG_STATE_HOME/bloodhound/daemon.log
// macOS:   $HOME/Library/Application Support/bloodhound/daemon.log
// Windows: %LOCALAPPDATA%\bloodhound\daemon.log
func DaemonLogPath() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "daemon.log"), nil
}
