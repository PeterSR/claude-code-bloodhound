package account

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/PeterSR/claude-code-bloodhound/internal/store"
)

func TestCurrentFollowsTheLoginAndRecordsNothing(t *testing.T) {
	home := t.TempDir()
	for _, k := range []string{"HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(k, home)
	}
	ctx := context.Background()
	s, err := store.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dir := filepath.Join(home, ".claude-work")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	login := func(uuid string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, ".claude.json"),
			[]byte(`{"oauthAccount":{"accountUuid":"`+uuid+`","emailAddress":"you@example.com"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	login("acc-1")
	id, _, err := Observe(ctx, s, dir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if a, _, err := Current(ctx, s, dir); err != nil || a.ID != id {
		t.Errorf("Current = %d, %v, want %d", a.ID, err, id)
	}
	before, _ := s.ListAccounts(ctx)
	login("acc-2")
	if _, _, err := Current(ctx, s, dir); !errors.Is(err, ErrNotSeen) {
		t.Errorf("err = %v, want ErrNotSeen", err)
	}
	if after, _ := s.ListAccounts(ctx); len(after) != len(before) {
		t.Errorf("%d accounts, had %d", len(after), len(before))
	}
}
