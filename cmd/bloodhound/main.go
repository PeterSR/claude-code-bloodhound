package main

import (
	"context"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/PeterSR/claude-code-bloodhound/internal/account"
	"github.com/PeterSR/claude-code-bloodhound/internal/config"
	"github.com/PeterSR/claude-code-bloodhound/internal/inbox"
	"github.com/PeterSR/claude-code-bloodhound/internal/store"
)

var rootCmd = &cobra.Command{
	Use:   "bloodhound",
	Short: "Track Claude Code subscription usage over time",
	Long: `Bloodhound captures Claude Code 5-hour and weekly quota usage,
classifies how tokens are spent, and surfaces actionable insights so you can
make educated decisions about how to use Claude Code today.`,
	SilenceUsage: true,
}

// accountFlag is the global --account: which Claude account's meter a
// command reads. 0 means the primary account (whoever the first of
// claude_dirs is logged in to).
var accountFlag int64

func init() {
	rootCmd.PersistentFlags().Int64Var(&accountFlag, "account", 0,
		"account id whose meter to read (see `bloodhound doctor`); default the primary account")
}

// cliAccount resolves --account against the store.
func cliAccount(ctx context.Context, s *store.Store) (int64, error) {
	if accountFlag > 0 {
		return accountFlag, nil
	}
	return s.PrimaryAccountID(ctx)
}

// sessionAccount is the account whose meter a session spends: who the config dir
// of its transcript is signed in to now. That is known before anything of the
// session is ingested, and when it was just moved to another account. Without a
// transcript the newest turn decides, and without a session it is the primary
// account. The id is 0 for an account that was not recorded yet, so that nobody
// takes the meter of another one for it.
func sessionAccount(ctx context.Context, s *store.Store, sessionUUID, transcript string) int64 {
	if sessionUUID == "" {
		id, _ := s.PrimaryAccountID(ctx)
		return id
	}
	if dir := config.SessionConfigDir(transcript); dir != "" {
		a, _, _ := account.Spending(ctx, s, sessionUUID, dir)
		return a.ID
	}
	id, _ := s.AccountForSession(ctx, sessionUUID)
	return id
}

func main() {
	// The daemon runs this same program as the agent that sessions see. That
	// process must not open the config or the database, so it never gets to the
	// commands.
	if handled, err := inbox.RunShim(os.Args[1:]); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
