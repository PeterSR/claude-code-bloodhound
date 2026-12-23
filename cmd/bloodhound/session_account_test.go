package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	wb "github.com/PeterSR/claude-code-weaverbird/provider"

	"github.com/PeterSR/claude-code-bloodhound/internal/account"
	"github.com/PeterSR/claude-code-bloodhound/internal/config"
	"github.com/PeterSR/claude-code-bloodhound/internal/statusline"
	"github.com/PeterSR/claude-code-bloodhound/internal/usage"
)

// A session of another account shows that account's numbers from its first status
// line on, before anything of it is ingested.
func TestNewSessionShowsItsOwnAccount(t *testing.T) {
	s, home := awayStore(t)
	ctx, now := context.Background(), time.Now()
	login := func(name, uuid string) string {
		t.Helper()
		dir := filepath.Join(home, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, ".claude.json")
		if name == ".claude" {
			file = dir + ".json"
		}
		if err := os.WriteFile(file, []byte(`{"oauthAccount":{"accountUuid":"`+uuid+`"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	reading := func(dir string, pct int) int64 {
		t.Helper()
		id, _, err := account.Observe(ctx, s, dir, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.RecordUsage(ctx, id, usage.Result{FetchedAt: now, OK: true, SessionPct: &pct, WeekPct: &pct}, nil); err != nil {
			t.Fatal(err)
		}
		return id
	}
	main, work, third := login(".claude", "main"), login(".claude-work", "work"), login(".claude-third", "third")
	mainID := reading(main, 11)
	workID := reading(work, 22)
	if err := s.SetPrimaryAccount(ctx, mainID); err != nil {
		t.Fatal(err)
	}
	show := func(session, transcript string) string {
		t.Helper()
		line := statusline.Render(ctx, config.Config{}, s, now, session, sessionAccount(ctx, s, session, transcript))
		raw, _ := json.Marshal(map[string]string{"session_id": session, "transcript_path": transcript})
		vals, err := weaverbirdValue(wb.Session{SessionID: session, Raw: raw}, nil)
		if err != nil {
			t.Fatal(err)
		}
		widgets := ""
		for _, v := range vals {
			widgets += v.FullText
		}
		pct := strings.SplitN(line, "/", 2)[0]
		if strings.HasSuffix(pct, "%") != strings.Contains(widgets, pct) {
			t.Errorf("the line says %q and the widgets %q", line, widgets)
		}
		return pct
	}
	in := func(dir string) string { return filepath.Join(dir, "projects", "-x", "new.jsonl") }
	for _, c := range []struct{ session, transcript, want string }{
		{"new", in(work), "22%"},
		{"new", in(main), "11%"},
		{"new", in(third), "no data"}, // not the numbers of another account
		{"new", "", "11%"},
		{"", "", "11%"},
	} {
		if got := show(c.session, c.transcript); got != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}

	// moved: its newest turn is still that of the other account
	if _, err := s.DB.Exec(`INSERT INTO turns (session_uuid, turn_idx, ts, ts_unix_ms, model, input_tokens, output_tokens, cache_read,
		cache_create_5m, cache_create_1h, gap_s, classification, project, source_path_hash, account_id)
		VALUES ('moved', 0, '', 1, 'some-model', 1, 1, 0, 0, 0, 0, 'normal', 'p', 'h', ?)`, workID); err != nil {
		t.Fatal(err)
	}
	if got := show("moved", in(main)); got != "11%" {
		t.Errorf("moved: %q", got)
	}
	if got := show("moved", ""); got != "22%" {
		t.Errorf("without a transcript: %q", got)
	}
}
