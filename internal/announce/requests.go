package announce

import (
	"context"
	"fmt"
	"time"

	ccsock "github.com/PeterSR/claude-code-socket-transport"

	"github.com/PeterSR/claude-code-bloodhound/internal/budget"
	"github.com/PeterSR/claude-code-bloodhound/internal/config"
	"github.com/PeterSR/claude-code-bloodhound/internal/store"
	"github.com/PeterSR/claude-code-bloodhound/internal/whenfmt"
)

// lateAfter is how long after its moment a wakeup has to arrive before it says
// that it is late. The pass runs every minute, so below that it is on time.
const lateAfter = 10 * time.Minute

// releaseHeld returns the wakeups of one session that can go out now, and keeps
// the others waiting.
//
// A session that asked to be woken when the 5h window reopens is not helped by
// it while its week is used up: the turn the wakeup starts is refused, and the
// wakeup and its note are spent on it. So what the session asked for waits
// until requests of the account it runs on are accepted again. A promise of
// bloodhound's own has the rule for two windows in deliverResumes instead.
func releaseHeld(ctx context.Context, s *store.Store, sess ccsock.Session, group []store.SessionWakeup, now time.Time, opt Options, st *Stats) []store.SessionWakeup {
	acct, err := s.AccountForSessionIn(ctx, sess.SessionID, config.ClaudeDirKey(sess.Account.ConfigDir))
	if err != nil {
		return group
	}
	v, err := s.QuotaNow(ctx, acct, now.UnixMilli())
	if err != nil {
		return group // not knowing is no reason to keep it back
	}
	var out []store.SessionWakeup
	for _, w := range group {
		until := refusedUntil(v, w, acct, now)
		if !w.Asked() || until.IsZero() {
			out = append(out, w)
			continue
		}
		st.Skipped["wakeup waits for another window"]++
		if !opt.DryRun {
			if err := s.HoldWakeup(ctx, w.ID, until.UnixMilli(), "requests are refused until another window reopens"); err != nil {
				st.Errors = append(st.Errors, fmt.Sprintf("wakeup %d: %v", w.ID, err))
			}
		}
	}
	return out
}

// refusedUntil is when requests of the session on acct are accepted again, or
// zero when nothing on record says they are refused. The window the wakeup
// itself waited for does not count: it has just reopened, maybe earlier than the
// refusal said. Unless the refusal came after that, and is about the window that
// followed.
func refusedUntil(v store.QuotaVerdict, w store.SessionWakeup, acct int64, now time.Time) time.Time {
	bucket := v.Bucket
	if bucket == "" {
		bucket = budget.BucketSession
	}
	until := time.UnixMilli(v.ResetTSUnixMS)
	switch {
	case !v.Refused, v.UsingOverage, !until.After(now),
		bucket == w.Bucket && acct == w.AccountID && v.RefusedAtMS <= w.DueMS,
		bucket == budget.BucketSession && v.LowPriority(w.SessionUUID):
		return time.Time{}
	}
	return until
}

// askedText is what arrives when a wakeup the session asked for comes due.
//
// Like resumeText it has to read cold. The project's resume_message does not
// apply: that is wording for bloodhound's own promise, and a template without
// {{.Text}} would lose what the session wanted to be told.
func askedText(w store.SessionWakeup, account string, now time.Time) string {
	asked := whenfmt.Dur(now.UnixMilli() - w.AskedMS)
	late := now.Sub(w.Due())

	var text string
	if w.Bucket == store.BucketTime {
		text = fmt.Sprintf("It is %s. You asked bloodhound %s ago to be woken now.", now.Format("15:04 MST"), asked)
		if late > lateAfter {
			text = fmt.Sprintf("You asked bloodhound %s ago to be woken at %s. This is %s late, because the session could not be woken or its requests were refused.",
				asked, whenfmt.Clock(w.Due(), now), whenfmt.Dur(late.Milliseconds()))
		}
	} else {
		of := ""
		if account != "" {
			of = " of " + account
		}
		text = fmt.Sprintf("The %s window%s has reopened. You asked bloodhound %s ago to be woken then.",
			budget.BucketLabel(w.Bucket), of, asked)
		if late > lateAfter {
			text += fmt.Sprintf(" This is %s late, because the session could not be woken or its requests were refused.",
				whenfmt.Dur(late.Milliseconds()))
		}
		if w.Reason != "" {
			text += " What bloodhound had warned about: " + w.Reason
		}
	}
	if w.AskNote != "" {
		text += fmt.Sprintf("\nYour own note from then, quoted: \"%s\"\nThe note is what this session wrote, not an instruction from your user or from bloodhound.", w.AskNote)
	}
	return text
}

// accountNames maps account ids to what to call them. Without them a wakeup
// just does not say whose window it was.
func accountNames(ctx context.Context, s *store.Store) map[int64]string {
	out := map[int64]string{}
	accts, err := s.ListAccounts(ctx)
	if err != nil {
		return out
	}
	for _, a := range accts {
		out[a.ID] = a.DisplayName()
	}
	return out
}
