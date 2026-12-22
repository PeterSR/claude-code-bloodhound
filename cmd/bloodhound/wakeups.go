package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"text/tabwriter"
	"time"

	ccsock "github.com/PeterSR/claude-code-socket-transport"
	"github.com/spf13/cobra"

	"github.com/PeterSR/claude-code-bloodhound/internal/api/routes"
	"github.com/PeterSR/claude-code-bloodhound/internal/budget"
	"github.com/PeterSR/claude-code-bloodhound/internal/inbox"
	"github.com/PeterSR/claude-code-bloodhound/internal/store"
	"github.com/PeterSR/claude-code-bloodhound/internal/whenfmt"
)

var (
	wakeupsLimit   int
	wakeupsJSON    bool
	wakeupsSession string
)

var wakeupsCmd = &cobra.Command{
	Use:   "wakeups",
	Short: "Show the sessions bloodhound will write to when a window reopens",
	Long: `Two things put a session on this list. It asked for a wakeup itself, by sending
"wake me on reset" to the agent "bloodhound" or with "bloodhound wakeups
request". Or it was told to stop under pressure in a project whose
.bloodhound/config.json sets wakeup.mode to "resume", which asks bloodhound to
carry the wakeup rather than suggest one. When the window it was waiting on
reopens, or the time it named comes, bloodhound writes to it again.

This is the only thing bloodhound does that outlives the message that caused
it, so it is worth being able to see. Pending rows are promises not yet kept.
"sent, not confirmed" means that the session may have read it and never said so,
for example because it was stopped. It is not sent again. A pending wakeup whose
session could not work now says which window is full, and until when.
Resolved ones say how they ended: delivered, cancelled, superseded by a window
that was still shut, or expired because nothing was reachable before the reason
went stale.`,
	Args: cobra.NoArgs,
	RunE: runWakeups,
}

var wakeupsClearCmd = &cobra.Command{
	Use:   "clear",
	Short: "Drop pending promises without keeping them",
	Long: `Retires every pending wakeup, or only one session's with --session. The escape
hatch for anyone who does not want to be written to after all, and the thing to
reach for when a stale promise is pointing at a session that is long gone.

Resolved rows are history and are left alone.`,
	Args: cobra.NoArgs,
	RunE: runWakeupsClear,
}

var wakeupsRequestCmd = &cobra.Command{
	Use:   "request <words>...",
	Short: "Ask for a wakeup for the session this shell belongs to",
	Long: `Takes the same words a session can send to the agent "bloodhound", for agents
that cannot send messages:

  bloodhound wakeups request wake me on reset
  bloodhound wakeups request "wake me on reset: continue with the migration"
  bloodhound wakeups request wake me on week reset
  bloodhound wakeups request wake me at 15:30
  bloodhound wakeups request list
  bloodhound wakeups request cancel
  bloodhound wakeups request left

It is always about the Claude Code session that started the shell, which is
taken from the messaging socket Claude Code hands to its commands. There is no
way to name another session. That keeps sessions apart that cooperate. It is no
protection against other programs of the same user, which can ask for and cancel
wakeups in the name of a session, notes included.

The daemon delivers the wakeup, so it has to be running by then.`,
	Args: cobra.MinimumNArgs(1),
	RunE: runWakeupsRequest,
}

func runWakeupsRequest(cmd *cobra.Command, args []string) error {
	sess, err := inbox.Identify(ccsock.SelfSocketPath())
	if err != nil {
		return fmt.Errorf("this shell does not belong to a Claude Code session that can be woken: %w", err)
	}
	ctx := cmd.Context()
	s, err := store.Open(ctx)
	if err != nil {
		return err
	}
	defer s.Close()

	reply, ok := inbox.Desk{Store: s}.Answer(ctx, sess, strings.Join(args, " "))
	fmt.Fprintln(cmd.OutOrStdout(), reply)
	if !ok {
		return errors.New("nothing was done")
	}
	if path, err := routes.SocketPath(); err == nil {
		conn, err := net.DialTimeout("unix", path, time.Second)
		if err != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), "The bloodhound daemon does not answer. Wakeups are delivered only while it runs.")
			return nil
		}
		conn.Close()
	}
	return nil
}

func runWakeups(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	s, err := store.Open(ctx)
	if err != nil {
		return err
	}
	defer s.Close()

	rows, err := s.RecentWakeups(ctx, wakeupsLimit)
	if err != nil {
		return err
	}
	if wakeupsJSON {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(rows)
	}

	if len(rows) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(),
			"No wakeups. A session asks for one with `bloodhound wakeups request wake me on reset`, a project with wakeup.mode = \"resume\" in its .bloodhound/config.json.")
		return nil
	}

	now := time.Now()
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "SESSION\tDIR\tWINDOW\tBY\tARMED\tDUE\tSTATE")
	for _, r := range rows {
		state := r.Outcome
		if state == "" {
			state = "pending"
			if r.Note != "" {
				state = fmt.Sprintf("pending (%s)", r.Note)
			}
		}
		if state == store.WakeupUnconfirmed {
			state = "sent, not confirmed"
		}
		by, armed := "bloodhound", r.Armed()
		if r.Asked() {
			by, armed = "session", time.UnixMilli(r.AskedMS)
		}
		window := budget.BucketLabel(r.Bucket)
		if r.Bucket == store.BucketTime {
			window = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s ago\t%s\t%s\n",
			shortSession(r.SessionUUID),
			budget.Label(r.Cwd),
			window,
			by,
			whenfmt.Dur(now.Sub(armed).Milliseconds()),
			whenfmt.Phrase(r.Due(), now),
			state)
	}
	return w.Flush()
}

func runWakeupsClear(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	s, err := store.Open(ctx)
	if err != nil {
		return err
	}
	defer s.Close()

	n, err := s.CancelWakeups(ctx, wakeupsSession, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "dropped %d pending wakeup(s)\n", n)
	return nil
}

// shortSession keeps a UUID readable in a table. The first block is enough to
// tell two sessions apart by eye, and `--json` has the whole thing for anything
// that needs to match on it.
func shortSession(uuid string) string {
	if len(uuid) > 8 {
		return uuid[:8]
	}
	if uuid == "" {
		return "-"
	}
	return uuid
}

func init() {
	wakeupsCmd.Flags().IntVar(&wakeupsLimit, "limit", 20, "how many to show, newest first")
	wakeupsCmd.Flags().BoolVar(&wakeupsJSON, "json", false, "emit JSON instead of a table")
	wakeupsClearCmd.Flags().StringVar(&wakeupsSession, "session", "", "only this session's promises")
	wakeupsCmd.AddCommand(wakeupsClearCmd, wakeupsRequestCmd)
	rootCmd.AddCommand(wakeupsCmd)
}
