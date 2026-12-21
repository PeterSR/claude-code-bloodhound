package store

import (
	"context"
	"testing"
	"time"

	"github.com/PeterSR/claude-code-bloodhound/internal/usage"
)

// Migration 0018 marks failed readings good only when their stored capture
// proves the session window was not on the panel. A truncated capture of a
// plan that did have one looks the same in the columns and must stay failed.
func TestMigration0018_RecoversOnlyProvenNoSessionReadings(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour)
	weekReset := at.Add(72 * time.Hour).Truncate(time.Minute)

	record := func(raw string, at time.Time) int64 {
		t.Helper()
		obs, err := s.RecordUsage(ctx, 1, usage.Result{
			OK:          false,
			Source:      usage.SourcePTY,
			FetchedAt:   at,
			WeekPct:     pctOf(61),
			WeekResetAt: &weekReset,
			Raw:         raw,
		}, nil)
		if err != nil {
			t.Fatalf("record: %v", err)
		}
		return obs.ID
	}
	noSession := record("  Settings  Status   Config   Usage   Stats\n  Total cost: $0.0000\n\n  Current week (all models)\n  ███  61% used\n", at)
	truncated := record("  Current week (all models)\n  ███  61% used\n", at.Add(time.Minute))
	withGauge := record("  Settings  Status   Config   Usage   Stats\n  Something\n  ██  16% used\n\n  Current week (all models)\n  ███  61% used\n", at.Add(2*time.Minute))

	body, err := migrationsFS.ReadFile("migrations/0018_session_window_absent.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.ExecContext(ctx, string(body)); err != nil {
		t.Fatalf("apply: %v", err)
	}

	for id, want := range map[int64]bool{noSession: true, truncated: false, withGauge: false} {
		var ok int
		if err := s.DB.QueryRowContext(ctx, `SELECT parse_ok FROM usage_observations WHERE id = ?`, id).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		if (ok == 1) != want {
			t.Errorf("observation %d: parse_ok=%d, want %v", id, ok, want)
		}
	}
}
