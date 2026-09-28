package usage

import (
	"errors"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"
)

// The usage endpoint's budget, as claude-swap measured it: roughly 28-30
// requests in any trailing 60 minutes per account, counted only for clients
// that are not Claude Code itself (so the pty path does not spend it). It is
// not a bucket with a refill rate. Capacity returns only as old requests age
// out of the hour, so a burst can saturate an account for a full hour, and
// every other machine or tool polling the same account shares it. Nothing
// reports how much is left; a 429 is the only signal.
//
// The numbers below are claude-swap's, kept identical so the two tools behave
// the same on a shared account. They aim for an average of at most one api
// request every three minutes, leaving headroom for anything else asking.
const (
	// MinAPIInterval is the normal floor between api polls of one account.
	MinAPIInterval = 180 * time.Second
	// UrgentAPIInterval is the cadence while an account is climbing close to
	// its limit. It is bounded by construction: either the meter reaches 100%
	// or it stops moving, and either way the next plan drops back out.
	UrgentAPIInterval = 60 * time.Second
	// UrgentFromPct is where urgent mode starts: within 15 points of full.
	UrgentFromPct = 85
	// MovementPct is how far the binding meter has to move between polls for
	// the account to count as being used right now.
	MovementPct = 1
	// jitterFrac spreads each planned poll by up to ±10%, so machines polling
	// one account drift apart instead of asking in lockstep.
	jitterFrac = 0.1
	// resetSlack is how long after a window resets the next poll may land at
	// the latest: a reading from before the reset is obsolete the moment it
	// passes.
	resetSlack = 60 * time.Second

	// edgeBackoff is the wait after a 429 with Retry-After: 0, the edge of a
	// saturated hour. Probing at most every five minutes lets capacity age
	// out faster than the probing spends it.
	edgeBackoff = 300 * time.Second
	// backoffBase and backoffCap shape the wait after repeated 429s:
	// 30s doubling per strike, capped at ten minutes.
	backoffBase = 30 * time.Second
	backoffCap  = 600 * time.Second
	// retryAfterMargin is added to a long Retry-After. Retrying right on the
	// server's deadline was measured to re-block for another full hour more
	// often than not.
	retryAfterMargin = 900 * time.Second
	// retryAfterMax bounds a long ask plus its margin, so a server answer can
	// never park an account's api for longer than one saturated hour and the
	// margin.
	retryAfterMax = time.Hour + retryAfterMargin

	// For an hour after any 429 (recent429Window), the planned cadence never
	// drops below post429MinInterval and each success stretches it by
	// post429Mult up to post429MaxInterval. Several machines sharing one
	// account each back off this way until their combined rate fits the
	// budget, with no coordination between them.
	post429MinInterval = 360 * time.Second
	post429MaxInterval = 1800 * time.Second
	post429Mult        = 1.5
	recent429Window    = time.Hour
)

// ErrAPIBackoff is the fallback reason while a dir's api is backed off after
// a rate limit.
var ErrAPIBackoff = errors.New("usage endpoint backed off after a rate limit")

// ErrAPINotDue is the fallback reason when a reading is due before the api's
// next planned slot: poll_interval is shorter than the api may go, or the
// api's cadence is still stretched after a recent rate limit.
var ErrAPINotDue = errors.New("usage endpoint not due yet")

// Cadence decides, per config dir, when the next poll is due and whether it
// may ask the api. A nil *Cadence never blocks and remembers nothing, which
// is what a one-shot caller wants.
//
// Each dir has two clocks. The api clock follows claude-swap's plan: halve
// the interval while the meter moves, stretch it while it does not, go
// urgent near the limit, back off after a 429. The fill-in clock keeps a
// reading from getting older than the configured poll interval: in auto
// mode, when the api's next slot is further out than that (it is backed off
// after a 429), the pty answers in between. The pty is Claude Code itself,
// so it does not spend the endpoint's budget.
type Cadence struct {
	fill    time.Duration // poll_interval: the oldest a reading should get
	ceiling time.Duration // the slowest the api clock ever plans

	mu   sync.Mutex
	dirs map[string]*dirCadence
	now  func() time.Time
	rand func() float64
}

type dirCadence struct {
	lastPoll time.Time // last poll by any source
	lastPct  int       // binding meter of the last good reading
	hasPct   bool

	nextAPI  time.Time     // the api clock's plan
	interval time.Duration // the interval that plan used
	blocked  time.Time     // hard backoff after a 429
	strikes  int           // consecutive 429s
	last429  time.Time
}

// NewCadence returns a Cadence for a daemon polling every pollInterval.
func NewCadence(pollInterval time.Duration) *Cadence {
	return &Cadence{
		fill:    pollInterval,
		ceiling: max(pollInterval, MinAPIInterval),
		dirs:    map[string]*dirCadence{},
		now:     time.Now,
		rand:    rand.Float64,
	}
}

func (c *Cadence) dir(d string) *dirCadence {
	st, ok := c.dirs[d]
	if !ok {
		st = &dirCadence{}
		c.dirs[d] = st
	}
	return st
}

// apiAt is when the api may next be asked.
func (st *dirCadence) apiAt() time.Time {
	if st.blocked.After(st.nextAPI) {
		return st.blocked
	}
	return st.nextAPI
}

// Due reports whether dir should be polled now under mode. A dir never
// polled before is always due.
func (c *Cadence) Due(dir, mode string) bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st, ok := c.dirs[dir]
	if !ok {
		return true
	}
	now := c.now()
	fillAt := st.lastPoll.Add(c.fill)
	switch mode {
	case ModePTY:
		return !now.Before(fillAt)
	case ModeAPI:
		return !now.Before(st.apiAt())
	}
	// Auto. A plan within its own jitter of the fill-in time is the api clock
	// running normally, and the pty stays out of its way.
	apiAt := st.apiAt()
	if apiAt.After(st.lastPoll.Add(c.fill + time.Duration(float64(c.fill)*jitterFrac))) {
		return !now.Before(fillAt)
	}
	return !now.Before(apiAt)
}

// NextAPI is when dir's api may next be asked, for the log. Zero for a dir
// the cadence has not seen.
func (c *Cadence) NextAPI(dir string) time.Time {
	if c == nil {
		return time.Time{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if st, ok := c.dirs[dir]; ok {
		return st.apiAt()
	}
	return time.Time{}
}

// apiBlocked reports why auto mode should skip the api right now, and until
// when. reason is nil when the api may be asked.
func (c *Cadence) apiBlocked(dir string) (until time.Time, reason error) {
	if c == nil {
		return time.Time{}, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st, ok := c.dirs[dir]
	if !ok {
		return time.Time{}, nil
	}
	now := c.now()
	switch {
	case now.Before(st.blocked):
		return st.apiAt(), ErrAPIBackoff
	case now.Before(st.nextAPI):
		return st.nextAPI, ErrAPINotDue
	}
	return time.Time{}, nil
}

// noteAPI records an api attempt and plans the next one.
func (c *Cadence) noteAPI(dir string, res Result, err error) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.dir(dir)
	now := c.now()
	st.lastPoll = now

	var ae *APIError
	switch {
	case err == nil:
		st.strikes = 0
		st.blocked = time.Time{}
		c.plan(st, res, now)
	case errors.As(err, &ae) && ae.Status == http.StatusTooManyRequests:
		st.strikes++
		st.last429 = now
		st.blocked = now.Add(rateLimitWait(st.strikes, ae.RetryAfter))
	default:
		// No token, an expired one, a server error: nothing says the budget
		// is involved, and the pty run that follows in auto mode refreshes an
		// expired token. Ask again at the normal cadence.
		st.nextAPI = now.Add(c.ceiling)
	}
	notePct(st, res, err)
}

// Defer counts dir as polled without reading it, for a dir that has nothing
// to read (no subscription login) or could not be looked at, so it is not
// retried on every tick.
func (c *Cadence) Defer(dir string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.dir(dir)
	st.lastPoll = c.now()
	if later := st.lastPoll.Add(c.ceiling); later.After(st.nextAPI) {
		st.nextAPI = later
	}
}

// notePTY records a pty poll.
func (c *Cadence) notePTY(dir string, res Result, err error) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.dir(dir)
	st.lastPoll = c.now()
	notePct(st, res, err)
}

func notePct(st *dirCadence, res Result, err error) {
	if pct, ok := bindingPct(res); ok && err == nil {
		st.lastPct, st.hasPct = pct, true
	}
}

// plan is claude-swap's plan_after_fetch for an account that is always the
// active one: bloodhound watches every account it polls, so there is no idle
// alternate to let drift.
func (c *Cadence) plan(st *dirCadence, res Result, now time.Time) {
	base := st.interval
	if base == 0 {
		base = MinAPIInterval
	}
	recent429 := !st.last429.IsZero() && now.Sub(st.last429) < recent429Window

	pct, ok := bindingPct(res)
	var interval time.Duration
	moving := false
	switch {
	case !ok || !st.hasPct:
		interval = MinAPIInterval
	case abs(pct-st.lastPct) >= MovementPct:
		moving = true
		interval = max(MinAPIInterval, base/2)
	default:
		// Floored so urgent mode's 60s snaps straight back to the normal
		// cadence once the meter stops, instead of decaying through 90s and
		// 135s polls the budget never meant.
		interval = min(c.ceiling, max(MinAPIInterval, time.Duration(float64(base)*1.5)))
	}
	if moving && !recent429 && pct >= UrgentFromPct {
		interval = UrgentAPIInterval
	}
	if recent429 {
		stretched := max(time.Duration(float64(base)*post429Mult), post429MinInterval)
		interval = min(post429MaxInterval, max(interval, stretched))
	}

	st.interval = interval
	next := now.Add(time.Duration(float64(interval) * (1 + jitterFrac*(2*c.rand()-1))))
	for _, r := range []*time.Time{res.SessionResetAt, res.WeekResetAt} {
		if r != nil && r.After(now) {
			if at := r.Add(resetSlack); at.Before(next) {
				next = at
			}
		}
	}
	st.nextAPI = next
}

// rateLimitWait is how long the api is left alone after the strikes-th 429
// in a row.
func rateLimitWait(strikes int, retryAfter time.Duration) time.Duration {
	curve := backoffCap
	if shift := strikes - 1; shift < 5 {
		curve = min(backoffBase<<max(shift, 0), backoffCap)
	}
	if retryAfter == 0 {
		// The saturated edge (or no header at all, which APIError cannot
		// tell apart from 0; both mean "not now" with no deadline).
		return min(max(curve, edgeBackoff), backoffCap)
	}
	if retryAfter > backoffCap {
		return min(retryAfter+retryAfterMargin, retryAfterMax)
	}
	return max(curve, retryAfter)
}

// bindingPct is the fuller of the two meters, the one that runs out first.
func bindingPct(res Result) (int, bool) {
	switch {
	case res.SessionPct != nil && res.WeekPct != nil:
		return max(*res.SessionPct, *res.WeekPct), true
	case res.SessionPct != nil:
		return *res.SessionPct, true
	case res.WeekPct != nil:
		return *res.WeekPct, true
	}
	return 0, false
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
