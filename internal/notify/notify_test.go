package notify

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/PeterSR/claude-code-bloodhound/internal/config"
)

func TestUndeliverableCoversTheQuietOutcomes(t *testing.T) {
	// The three that mean "nobody was listening" rather than "this is broken".
	// A caller notifying opportunistically branches on exactly this set, so a
	// new error escaping it silently turns a skip into a failure.
	for _, err := range []error{ErrNoSuchSession, ErrNoInbox, ErrUnreachable} {
		if !Undeliverable(err) {
			t.Errorf("Undeliverable(%v) = false, want true", err)
		}
		wrapped := fmt.Errorf("%w: session abc", err)
		if !Undeliverable(wrapped) {
			t.Errorf("Undeliverable(wrapped %v) = false, want true; Send wraps every one of these", err)
		}
	}

	for _, err := range []error{ErrEmptyText, errors.New("registry unreadable"), nil} {
		if Undeliverable(err) {
			t.Errorf("Undeliverable(%v) = true, want false", err)
		}
	}
}

func TestTargetString(t *testing.T) {
	tests := []struct {
		name string
		tgt  Target
		want string
	}{
		{"session", Target{SessionID: "abc"}, "session abc"},
		{"name", Target{Name: "myapp"}, "name myapp"},
		{"pid", Target{PID: 4242}, "pid 4242"},
		{"empty", Target{}, "no target"},
		// SessionID wins when several are set: it is the only one safe against
		// a recycled PID, so it is what Resolve keys on too.
		{"session wins", Target{SessionID: "abc", Name: "myapp", PID: 1}, "session abc"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.tgt.String(); got != tc.want {
				t.Errorf("String() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSendRefusesEmptyTextBeforeTouchingTheRegistry(t *testing.T) {
	// A frame with empty content is silently dropped by the receiver, so an
	// empty send would look like success and deliver nothing. Refuse it here,
	// and refuse it before the registry read so the check holds on a machine
	// with no sessions at all.
	for _, text := range []string{"", "   ", "\n\t "} {
		if _, err := New().Send(t.Context(), Target{SessionID: "abc"}, text); !errors.Is(err, ErrEmptyText) {
			t.Errorf("Send(%q) error = %v, want ErrEmptyText", text, err)
		}
	}
}

func TestResolveWithNoTargetSaysSo(t *testing.T) {
	_, err := New().Resolve(Target{})
	if !errors.Is(err, ErrNoSuchSession) {
		t.Errorf("Resolve(empty) error = %v, want ErrNoSuchSession", err)
	}
}

func TestZeroSenderIsUsable(t *testing.T) {
	// Documented in the type comment; a nil client would panic on first use.
	var s Sender
	if _, err := s.Send(t.Context(), Target{SessionID: "abc"}, ""); !errors.Is(err, ErrEmptyText) {
		t.Errorf("zero Sender error = %v, want ErrEmptyText (not a nil-client panic)", err)
	}
}

func TestSessionsCoverEveryWatchedDir(t *testing.T) {
	home := t.TempDir()
	for _, k := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME"} {
		t.Setenv(k, home)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	var dirs []string
	for i, name := range []string{"one", "two", "not-watched"} {
		dir := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
			t.Fatal(err)
		}
		entry := fmt.Sprintf(`{"sessionId": "s-%s", "name": "n"}`, name)
		if err := os.WriteFile(filepath.Join(dir, "sessions", fmt.Sprintf("%d.json", 4000000+i)), []byte(entry), 0o600); err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, dir)
	}
	if err := config.Save(config.Config{ClaudeDirs: dirs[:2]}); err != nil {
		t.Fatal(err)
	}
	got, err := Sessions()
	if err != nil || len(got) != 2 {
		t.Fatalf("%v %+v", err, got)
	}
	for i, name := range []string{"one", "two"} {
		if got[i].SessionID != "s-"+name || got[i].Account.ConfigDir != dirs[i] {
			t.Errorf("%d: %+v", i, got[i])
		}
	}
	if _, err := New().Resolve(Target{SessionID: "s-two"}); !errors.Is(err, ErrNoInbox) {
		t.Errorf("the second account's session: %v", err)
	}
}
