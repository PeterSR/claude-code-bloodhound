package store

import (
	"context"
	"os"
	"os/exec"
	"sync"
	"testing"
)

// Every statusline runs `bloodhound status`, so after an upgrade several
// processes open the old database at the same moment as the new daemon.
func TestProcessesThatStartTogetherMigrateOnce(t *testing.T) {
	if os.Getenv("BLOODHOUND_TEST_OPEN") != "" {
		s, err := Open(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
		return
	}
	s, ctx := budgetStore(t)
	latest, err := s.SchemaVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Back to the database of a version before.
	for _, stmt := range []string{
		`DROP TABLE session_wakeups`,
		`DELETE FROM schema_migrations WHERE version = 14 OR version >= 19`,
	} {
		if _, err := s.DB.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	body, err := migrationsFS.ReadFile("migrations/0014_session_wakeups.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(string(body) + `; INSERT INTO schema_migrations (version) VALUES (14)`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 12 {
		cmd := exec.Command(exe, "-test.run=^TestProcessesThatStartTogetherMigrateOnce$")
		cmd.Env = append(os.Environ(), "BLOODHOUND_TEST_OPEN=1")
		wg.Go(func() {
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%v\n%s", err, out)
			}
		})
	}
	wg.Wait()
	if s, err = Open(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if v, err := s.SchemaVersion(ctx); err != nil || v != latest {
		t.Errorf("version %d, %v, want %d", v, err, latest)
	}
}
