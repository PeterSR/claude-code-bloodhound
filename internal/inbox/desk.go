// Package inbox lets Claude Code sessions ask bloodhound for something.
//
// Everything else bloodhound says to a session it says on its own account. Here
// a session writes first: "wake me on reset", "list", "cancel", "left". The
// daemon shows itself as an agent named "bloodhound" in the agent list of every
// watched account (Service), and sessions reach it with the SendMessage they
// already have. `bloodhound wakeups request` takes the same words from a shell.
// Both go through Parse and Desk, so they cannot drift apart.
//
// Whose request it is comes from the socket the message was sent from and the
// registry entry that socket belongs to (Identify), never from the text or from
// a name. So a session can only make, see and cancel wakeups for itself.
package inbox

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	ccsock "github.com/PeterSR/claude-code-socket-transport"

	"github.com/PeterSR/claude-code-bloodhound/internal/account"
	"github.com/PeterSR/claude-code-bloodhound/internal/api/routes"
	"github.com/PeterSR/claude-code-bloodhound/internal/budget"
	"github.com/PeterSR/claude-code-bloodhound/internal/config"
	"github.com/PeterSR/claude-code-bloodhound/internal/events"
	"github.com/PeterSR/claude-code-bloodhound/internal/nowstate"
	"github.com/PeterSR/claude-code-bloodhound/internal/store"
	"github.com/PeterSR/claude-code-bloodhound/internal/whenfmt"
)

// Help is the answer to "help". Its first line is enough to do it right.
const Help = `Send one of these lines: "wake me on reset", "wake me on week reset", "wake me at 15:30", "wake me in 2h", "list", "cancel", "left".
A wakeup can carry a note that comes back with it: "wake me on reset: continue with the migration".
"on reset" is the 5h window. Times are on this machine's clock: 15:30, 3pm, tomorrow 9:00, fri 15:30, 2026-01-31 09:00.
"list" shows what is waiting for this session, "cancel" drops all of it, "cancel 5h", "cancel week" or "cancel 12" one of it, "left" says how much of the limits is left.`

// notUnderstood is the answer to anything else.
const notUnderstood = "Not understood, so nothing was changed. " + Help

// Desk answers the request of one session.
type Desk struct {
	Store *store.Store
	// Now is the clock, time.Now when nil. Its location is the time zone.
	Now func() time.Time
}

func (d Desk) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// Answer does what sess asks for and returns what to tell it. ok is false when
// it was not done.
func (d Desk) Answer(ctx context.Context, sess ccsock.Session, text string) (reply string, ok bool) {
	now := d.now()
	req := Parse(text, now)
	var err error
	switch req.Verb {
	case VerbHelp:
		return Help, true
	case VerbWake:
		reply, ok, err = d.wake(ctx, sess, req, now)
	case VerbList:
		reply, err = d.list(ctx, sess, now)
		ok = true
	case VerbCancel:
		reply, ok, err = d.cancel(ctx, sess, req, now)
	case VerbLeft:
		reply, ok, err = d.left(ctx, sess, now)
	default:
		return notUnderstood, false
	}
	if err != nil {
		return fmt.Sprintf("That did not work just now: %v. Send it again in a minute.", err), false
	}
	return reply, ok
}

// account is the account whose limits sess is spending.
//
// That is who its config dir is signed in to at this moment. The account of the
// session's newest turn, which the rest of bloodhound goes by, lags behind a
// session that was just moved to another account, and that is when a session
// is likely to ask. It is the fallback for a state file that cannot be read.
func (d Desk) account(ctx context.Context, sess ccsock.Session) (acct store.Account, metered bool, err error) {
	acct, ident, err := account.Current(ctx, d.Store, sess.Account.ConfigDir)
	if err == nil || errors.Is(err, account.ErrNotSeen) {
		return acct, ident.OAuth, err
	}
	id, err := d.Store.AccountForSessionIn(ctx, sess.SessionID, config.ClaudeDirKey(sess.Account.ConfigDir))
	if err != nil {
		return store.Account{}, false, err
	}
	accts, err := d.Store.ListAccounts(ctx)
	if err != nil {
		return store.Account{}, false, err
	}
	for _, a := range accts {
		if a.ID == id {
			return a, true, nil
		}
	}
	return store.Account{}, false, account.ErrNotSeen
}

// meter reads the limits of an account together with the newest event they
// include. A poll that is being written down meanwhile either is in both or in
// neither, so its window.reset is never mistaken for a later one.
func (d Desk) meter(ctx context.Context, acct int64, now time.Time) (*routes.NowResponse, int64, error) {
	last, err := events.MaxID(ctx, d.Store.DB)
	for range 5 {
		if err != nil {
			return nil, 0, err
		}
		pool, perr := nowstate.Compute(ctx, d.Store, acct, now)
		if perr != nil {
			return nil, 0, perr
		}
		var after int64
		if after, err = events.MaxID(ctx, d.Store.DB); err == nil && after == last {
			return pool, last, nil
		}
		last = after
	}
	if err == nil {
		err = errors.New("the log is being written to")
	}
	return nil, 0, err
}

// window picks one limit window out of a reading, and when it resets. The time
// is zero when that is not known. A refusal on record names it more exactly than
// the panel does, and can be newer.
func window(pool *routes.NowResponse, bucket string, now time.Time) (*routes.NowWindow, time.Time) {
	win := pool.Session
	if bucket == budget.BucketWeek {
		win = pool.Week
	}
	var at time.Time
	if win != nil {
		at, _ = time.Parse(time.RFC3339, win.ResetTSISO)
	}
	if q := pool.Quota; q != nil && q.Refused && q.Bucket == bucket && !at.After(now) {
		if t, err := time.Parse(time.RFC3339, q.ResetTSISO); err == nil {
			at = t
		}
	}
	return win, at
}

// unread reports whether no poll of the account has read its limits yet.
func unread(pool *routes.NowResponse) bool {
	return pool.LastPoll == nil || !pool.LastPoll.ParseOK && pool.Session == nil && pool.Week == nil
}

const insteadAt = `Or name a time yourself: "wake me at 15:30".`

func (d Desk) wake(ctx context.Context, sess ccsock.Session, req Request, now time.Time) (string, bool, error) {
	if req.Problem != "" {
		return fmt.Sprintf("Not noted: %s. It is %s on this machine. Example: \"wake me tomorrow 9:00\".", req.Problem, whenfmt.Clock(now, now)), false, nil
	}
	w := store.SessionWakeup{
		SessionUUID: sess.SessionID,
		PID:         sess.PID,
		Cwd:         sess.CWD,
		Bucket:      req.Bucket,
		AskedMS:     now.UnixMilli(),
		AskNote:     req.Note,
	}
	acct, metered, err := d.account(ctx, sess)
	due, what, use := req.At, "", ""
	if req.Bucket != store.BucketTime {
		label := budget.BucketLabel(req.Bucket)
		switch {
		case errors.Is(err, account.ErrNotSeen) || err == nil && !metered:
			why := "bloodhound has not read the account of this session yet. Send it again in a few minutes."
			if !metered {
				why = "this session does not run on a Claude subscription, so there is no limit window to wait for."
			}
			return fmt.Sprintf("Not noted: %s %s", why, insteadAt), false, nil
		case err != nil:
			return "", false, err
		}
		pool, last, err := d.meter(ctx, acct.ID, now)
		if err != nil {
			return "", false, err
		}
		win, at := window(pool, req.Bucket, now)
		switch {
		case unread(pool) && at.IsZero():
			return fmt.Sprintf("Not noted: there is no usage reading of %s yet, so it is not known when the %s window resets. Send it again in a few minutes. %s",
				acct.DisplayName(), label, insteadAt), false, nil
		case win == nil && at.IsZero():
			return fmt.Sprintf("Not noted: the latest usage reading of %s shows no %s limit. %s", acct.DisplayName(), label, insteadAt), false, nil
		case at.IsZero():
			return fmt.Sprintf("Not noted: the %s window of %s is at %d%%, and it is not known when it resets. It may not have started. Send it again in a few minutes. %s",
				label, acct.DisplayName(), win.Pct, insteadAt), false, nil
		case !at.After(now):
			return fmt.Sprintf("Not noted: the %s window of %s has reopened already, %s ago, so there is nothing to wait for. The window after it can be waited for once there is a new reading, in a few minutes. %s",
				label, acct.DisplayName(), whenfmt.Dur(now.Sub(at).Milliseconds()), insteadAt), false, nil
		}
		w.AfterEventID = last
		due = at
		what = fmt.Sprintf("when the %s window of %s reopens, ", label, acct.DisplayName())
		if win != nil {
			use = fmt.Sprintf(" The window is at %d%% now.", win.Pct)
		}
	}
	w.AccountID = acct.ID
	w.DueMS = due.UnixMilli()
	w.ExpireMS = due.Add(store.RequestGrace).UnixMilli()

	noted, err := d.Store.RequestWakeup(ctx, w)
	if errors.Is(err, store.ErrTooManyWakeups) {
		return fmt.Sprintf("Not noted: %d times are waiting for this session already, which is the most. \"list\" shows them, \"cancel <number>\" drops one.", store.MaxTimedWakeups), false, nil
	}
	if err != nil {
		return "", false, err
	}

	reply := fmt.Sprintf("Noted (#%d): bloodhound will write to this session %s%s (in %s).%s",
		noted.ID, what, whenfmt.Clock(due, now), whenfmt.Dur(due.Sub(now).Milliseconds()), use)
	if noted.Promised() {
		reply += " It had promised that already after its warning, and it is still one wakeup."
	}
	if noted.AskNote != "" {
		reply += fmt.Sprintf("\nWith your note: \"%s\"", noted.AskNote)
	}
	if req.NoteCut {
		reply += fmt.Sprintf("\nThe note was cut to %d characters.", MaxNote)
	}
	return reply + fmt.Sprintf("\nThis session can stop until then. To undo it: \"cancel %d\".", noted.ID), true, nil
}

// describe is one waiting wakeup in a line.
func describe(w store.SessionWakeup, names map[int64]string, now time.Time) string {
	what := "a time you named"
	if w.Bucket != store.BucketTime {
		what = fmt.Sprintf("the %s window", budget.BucketLabel(w.Bucket))
		if n := names[w.AccountID]; n != "" {
			what += " of " + n
		}
	}
	due := fmt.Sprintf("%s (in %s)", whenfmt.Clock(w.Due(), now), whenfmt.Dur(w.Due().Sub(now).Milliseconds()))
	if !w.Due().After(now) {
		due = fmt.Sprintf("due since %s, not delivered yet", whenfmt.Clock(w.Due(), now))
	}
	line := fmt.Sprintf("#%d %s: %s", w.ID, what, due)
	if !w.Asked() {
		line += ", promised by bloodhound"
	}
	if w.AskNote != "" {
		line += fmt.Sprintf(", note \"%s\"", w.AskNote)
	}
	return line
}

func (d Desk) names(ctx context.Context) map[int64]string {
	out := map[int64]string{}
	accts, _ := d.Store.ListAccounts(ctx)
	for _, a := range accts {
		out[a.ID] = a.DisplayName()
	}
	return out
}

func (d Desk) list(ctx context.Context, sess ccsock.Session, now time.Time) (string, error) {
	pending, err := d.Store.PendingWakeupsFor(ctx, sess.SessionID)
	if err != nil {
		return "", err
	}
	if len(pending) == 0 {
		return `Nothing is waiting for this session. "wake me on reset" notes a wakeup.`, nil
	}
	names := d.names(ctx)
	lines := []string{fmt.Sprintf("Waiting for this session: %d.", len(pending))}
	for _, w := range pending {
		lines = append(lines, describe(w, names, now))
	}
	return strings.Join(lines, "\n"), nil
}

func (d Desk) cancel(ctx context.Context, sess ccsock.Session, req Request, now time.Time) (string, bool, error) {
	pending, err := d.Store.PendingWakeupsFor(ctx, sess.SessionID)
	if err != nil {
		return "", false, err
	}
	names := d.names(ctx)
	var lines []string
	for _, w := range pending {
		if req.ID != 0 && w.ID != req.ID || req.Bucket != "" && w.Bucket != req.Bucket {
			continue
		}
		gone, err := d.Store.CancelWakeupFor(ctx, sess.SessionID, w.ID, now.UnixMilli())
		if err != nil {
			return "", false, err
		}
		if gone {
			lines = append(lines, describe(w, names, now))
		}
	}
	if len(lines) == 0 {
		return `Nothing was cancelled: no such wakeup is waiting for this session. "list" shows what is.`, false, nil
	}
	return fmt.Sprintf("Cancelled: %d.\n%s", len(lines), strings.Join(lines, "\n")), true, nil
}

func (d Desk) left(ctx context.Context, sess ccsock.Session, now time.Time) (string, bool, error) {
	acct, metered, err := d.account(ctx, sess)
	switch {
	case errors.Is(err, account.ErrNotSeen) && metered:
		return "Not known: bloodhound has not read the account of this session yet. Send it again in a few minutes.", false, nil
	case err != nil && !errors.Is(err, account.ErrNotSeen):
		return "", false, err
	case !metered:
		return "This session does not run on a Claude subscription, so there are no limits to read.", false, nil
	}
	pool, _, err := d.meter(ctx, acct.ID, now)
	if err != nil {
		return "", false, err
	}
	if unread(pool) {
		return fmt.Sprintf("Not known: there is no usage reading of %s yet. Send it again in a few minutes.", acct.DisplayName()), false, nil
	}
	parts := []string{fmt.Sprintf("Left on %s:", acct.DisplayName())}
	stale := ""
	for _, bucket := range []string{budget.BucketSession, budget.BucketWeek} {
		win, at := window(pool, bucket, now)
		if win == nil {
			continue
		}
		line := fmt.Sprintf("%d%% of the %s window (%d%% used)", max(0, 100-win.Pct), budget.BucketLabel(bucket), win.Pct)
		switch {
		case at.After(now):
			line += fmt.Sprintf(", resets %s (in %s)", whenfmt.Clock(at, now), whenfmt.Dur(at.Sub(now).Milliseconds()))
		case !at.IsZero():
			line += fmt.Sprintf(", but it has reset since, at %s", whenfmt.Clock(at, now))
		}
		if win.CapState == routes.CapRefused {
			line += ", requests are being refused"
		}
		if win.Stale {
			stale = win.StaleTSISO
		}
		parts = append(parts, line+".")
	}
	if len(parts) == 1 {
		return fmt.Sprintf("Not known: the latest usage reading of %s shows no limits.", acct.DisplayName()), false, nil
	}
	age := pool.LastPoll.AgeS
	if t, err := time.Parse(time.RFC3339, stale); err == nil {
		age = int64(now.Sub(t).Seconds())
	}
	return strings.Join(append(parts, fmt.Sprintf("Read %s ago.", whenfmt.Dur(max(0, age)*1000))), " "), true, nil
}
