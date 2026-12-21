// Package config resolves per-OS paths and loads/saves the JSON config file.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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

// discoverClaudeDirs finds the machine's accounts as the
// claude-code-multi-account spec describes them.
func discoverClaudeDirs() ([]string, error) {
	in, err := multiaccount.FromProcess()
	if err != nil {
		return nil, fmt.Errorf("find Claude Code accounts: %w", err)
	}
	found, err := multiaccount.SelectAccounts(in, nil)
	if err != nil {
		return nil, fmt.Errorf("find Claude Code accounts: %w", err)
	}
	def, err := DefaultClaudeDir()
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, a := range found {
		if ClaudeDirKey(a.ConfigDir) == ClaudeDirKey(def) {
			dirs = append([]string{a.ConfigDir}, dirs...)
		} else {
			dirs = append(dirs, a.ConfigDir)
		}
	}
	if len(dirs) == 0 {
		return nil, ErrNoClaudeDirs
	}
	return dirs, nil
}

// ClaudeDirKey is the name to store something about a config dir under: its
// real path. ~/.claude and ~/.claude-<name> can be links that are switched or
// renamed, and the files behind them must not change owner when that happens.
func ClaudeDirKey(dir string) string {
	if runtime.GOOS == "windows" {
		// Links to directories are usually junctions there, which EvalSymlinks
		// does not follow.
		for range 40 {
			target, err := os.Readlink(dir)
			if err != nil {
				break
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(dir), target)
			}
			dir = target
		}
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		return real
	}
	return filepath.Clean(dir)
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
