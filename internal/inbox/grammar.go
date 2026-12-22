package inbox

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/PeterSR/claude-code-bloodhound/internal/budget"
	"github.com/PeterSR/claude-code-bloodhound/internal/store"
)

// Verb is what a session asks for.
type Verb int

const (
	// VerbUnknown is anything the grammar does not know. It changes nothing.
	VerbUnknown Verb = iota
	VerbHelp
	VerbWake
	VerbList
	VerbCancel
	VerbLeft
	// VerbNone is a courtesy such as "thanks", which needs no answer.
	VerbNone
)

// Request is one parsed message.
type Request struct {
	Verb Verb
	// Bucket is the window to wake for or to cancel: budget.BucketSession,
	// budget.BucketWeek, or store.BucketTime for a moment on the clock. Empty on
	// a cancel means everything.
	Bucket string
	// At is the moment, for store.BucketTime.
	At time.Time
	// ID is the one wakeup to cancel, 0 when the message named none.
	ID int64
	// Note is what the session wants to read when it is woken, cleaned.
	Note string
	// NoteCut is set when the note was longer than MaxNote.
	NoteCut bool
	// Problem says what is wrong with a time that was understood to be one.
	Problem string
}

const (
	// MaxNote bounds a note, in characters. It comes back into a conversation,
	// so it is a reminder and not a document.
	MaxNote = 500
	// maxRead bounds how much of a message is looked at.
	maxRead = 8 << 10
	// maxAhead bounds how far off a moment can be. It is longer than the longest
	// window and as long as the log keeps anything.
	maxAhead = 14 * 24 * time.Hour
)

// Parse reads one message. now supplies the clock and the time zone.
//
// The grammar is a fixed list of words on purpose, without any guessing: every
// word of the message, up to the note, has to be one it knows. So "do not wake
// me on reset" is not understood, rather than understood as its opposite.
func Parse(text string, now time.Time) Request {
	if len(text) > maxRead {
		text = text[:maxRead]
	}
	head, note, hasNote := splitNote(strings.TrimSpace(text))
	head = normalize(head)
	words := strings.Fields(head)
	if len(words) == 0 {
		return Request{}
	}

	if words[0] == "wake" {
		req := parseWake(words[1:], now)
		if req.Verb == VerbWake {
			req.Note, req.NoteCut = CleanNote(note)
		}
		return req
	}
	if hasNote && note != "" {
		// Only a wakeup takes a note. Anything else with more text behind it is
		// a sentence that happens to begin like a request.
		return Request{}
	}
	switch head {
	case "help", "commands", "what can you do":
		return Request{Verb: VerbHelp}
	case "list", "list wakeups", "list my wakeups", "wakeups", "my wakeups", "pending", "waiting",
		"what is waiting", "what is waiting for me", "whats waiting", "whats waiting for me":
		return Request{Verb: VerbList}
	case "left", "usage", "limits", "status", "whats left", "what is left", "how much is left",
		"how much is left now", "how much do i have left":
		return Request{Verb: VerbLeft}
	}
	if words[0] == "cancel" {
		return parseCancel(words[1:])
	}
	if !slices.ContainsFunc(words, func(w string) bool { return !courtesies[w] }) {
		return Request{Verb: VerbNone}
	}
	return Request{}
}

var courtesies = wordSet("ok okay thanks thank you got it noted great perfect good understood cheers bloodhound")

func wordSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(s) {
		out[w] = true
	}
	return out
}

// splitNote cuts a message into the request and the note behind it: after the
// first line break, colon or spaced dash. A colon between two digits belongs to
// a time.
func splitNote(s string) (head, note string, found bool) {
	digit := func(i int) bool { return i >= 0 && i < len(s) && s[i] >= '0' && s[i] <= '9' }
	for i, r := range s {
		switch r {
		case ':':
			if digit(i-1) && digit(i+1) {
				continue
			}
		case '\n', '\r':
		case '-', '\u2013', '\u2014':
			next := i + utf8.RuneLen(r)
			if i == 0 || s[i-1] != ' ' || next >= len(s) || s[next] != ' ' {
				continue
			}
		default:
			continue
		}
		return s[:i], strings.TrimSpace(s[i+utf8.RuneLen(r):]), true
	}
	return s, "", false
}

// normalize lowers a request and takes away what does not matter in it.
func normalize(s string) string {
	s = strings.ToLower(s)
	s = strings.NewReplacer("'", "", "\u2019", "", "five-hour", "5h", "five hour", "5h", "5-hour", "5h", "5 hour", "5h").Replace(s)
	words := strings.Fields(s)
	for i, w := range words {
		words[i] = strings.Trim(w, ".,!?;`\"")
	}
	words = slices.DeleteFunc(words, func(w string) bool { return w == "" || w == "please" })
	return strings.Join(words, " ")
}

var (
	// Words around a window that carry no choice.
	windowFill   = wordSet("on at after when the my next window limit quota usage it is again")
	windowReset  = wordSet("reset resets reopens reopen opens open")
	windowOfFive = wordSet("5h session")
	windowOfWeek = wordSet("week weekly")
)

func parseWake(words []string, now time.Time) Request {
	for _, w := range []string{"me", "up"} {
		if len(words) > 0 && words[0] == w {
			words = words[1:]
		}
	}
	if len(words) == 0 {
		return Request{}
	}
	if req, ok := parseWindow(words); ok {
		return req
	}
	at, isTime, problem := parseTime(words, now)
	switch {
	case !isTime:
		return Request{}
	case problem != "":
		return Request{Verb: VerbWake, Bucket: store.BucketTime, Problem: problem}
	}
	return Request{Verb: VerbWake, Bucket: store.BucketTime, At: at}
}

func parseWindow(words []string) (Request, bool) {
	var reset, five, week bool
	for _, w := range words {
		switch {
		case windowReset[w]:
			reset = true
		case windowOfFive[w]:
			five = true
		case windowOfWeek[w]:
			week = true
		case !windowFill[w]:
			return Request{}, false
		}
	}
	if !reset || five && week {
		return Request{}, false
	}
	req := Request{Verb: VerbWake, Bucket: budget.BucketSession}
	if week {
		req.Bucket = budget.BucketWeek
	}
	return req, true
}

func parseCancel(words []string) Request {
	req := Request{Verb: VerbCancel}
	switch strings.Join(words, " ") {
	case "", "all", "everything", "it", "wakeup", "wakeups", "my wakeup", "my wakeups", "all wakeups", "all my wakeups":
		return req
	}
	if len(words) != 1 {
		return Request{}
	}
	switch {
	case windowOfFive[words[0]]:
		req.Bucket = budget.BucketSession
	case windowOfWeek[words[0]]:
		req.Bucket = budget.BucketWeek
	default:
		id, err := strconv.ParseInt(strings.TrimPrefix(words[0], "#"), 10, 64)
		if err != nil || id <= 0 {
			return Request{}
		}
		req.ID = id
	}
	return req
}

var (
	clockRe    = regexp.MustCompile(`^(\d{1,2})(?::(\d{2}))?(am|pm)?$`)
	dateRe     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	durationRe = regexp.MustCompile(`^(\d{1,5})(days?|d|hours?|hrs?|h|minutes?|mins?|m)`)
	weekdays   = map[string]time.Weekday{
		"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday,
		"thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday,
	}
)

// parseTime reads a moment. isTime is false when the words are not one at all,
// and problem says what is wrong with one that cannot be used.
func parseTime(words []string, now time.Time) (at time.Time, isTime bool, problem string) {
	switch words[0] {
	case "in":
		at, isTime = parseIn(strings.Join(words[1:], ""), now)
	case "at", "on", "today", "tomorrow":
		at, isTime = parseAt(words, now)
	default:
		if _, ok := weekdayOf(words[0]); ok || dateRe.MatchString(words[0]) {
			at, isTime = parseAt(words, now)
		}
	}
	switch {
	case !isTime:
		return time.Time{}, false, ""
	case !at.After(now):
		return time.Time{}, true, "that moment has passed already"
	case at.Sub(now) > maxAhead:
		return time.Time{}, true, fmt.Sprintf("that is more than %d days ahead", int(maxAhead.Hours()/24))
	}
	return at, true, ""
}

func parseIn(s string, now time.Time) (time.Time, bool) {
	var d time.Duration
	for s != "" {
		m := durationRe.FindStringSubmatch(s)
		if m == nil {
			return time.Time{}, false
		}
		n, _ := strconv.Atoi(m[1])
		unit := time.Minute
		switch m[2][0] {
		case 'd':
			unit = 24 * time.Hour
		case 'h':
			unit = time.Hour
		}
		d += time.Duration(n) * unit
		s = strings.TrimPrefix(s[len(m[0]):], "and")
	}
	// To the minute, which is how often anybody looks, and rounded up so that
	// it is never early.
	return now.Add(d + time.Minute - 1).Truncate(time.Minute), d > 0
}

func weekdayOf(w string) (time.Weekday, bool) {
	if len(w) < 3 {
		return 0, false
	}
	d, ok := weekdays[w[:3]]
	return d, ok && (len(w) == 3 || w == strings.ToLower(d.String()))
}

func parseAt(words []string, now time.Time) (time.Time, bool) {
	words = slices.DeleteFunc(slices.Clone(words), func(w string) bool { return w == "at" || w == "on" })
	if len(words) == 1 {
		if at, err := time.Parse(time.RFC3339, strings.ToUpper(words[0])); err == nil {
			return at, true
		}
		if date, clock, ok := strings.Cut(words[0], "t"); ok && dateRe.MatchString(date) {
			words = []string{date, clock}
		}
	}
	// "3 pm"
	if n := len(words); n > 1 && (words[n-1] == "am" || words[n-1] == "pm") {
		words = append(words[:n-2], words[n-2]+words[n-1])
	}
	if len(words) == 0 || len(words) > 2 {
		return time.Time{}, false
	}
	hour, minute, ok := parseClock(words[len(words)-1])
	if !ok {
		return time.Time{}, false
	}
	on := func(y int, m time.Month, d int) time.Time {
		return time.Date(y, m, d, hour, minute, 0, 0, now.Location())
	}
	y, m, d := now.Date()
	if len(words) == 1 {
		if at := on(y, m, d); at.After(now) {
			return at, true
		}
		return on(y, m, d+1), true
	}
	switch day := words[0]; {
	case day == "today":
		return on(y, m, d), true
	case day == "tomorrow":
		return on(y, m, d+1), true
	case dateRe.MatchString(day):
		date, err := time.Parse(time.DateOnly, day)
		if err != nil {
			return time.Time{}, false
		}
		return on(date.Date()), true
	default:
		wd, ok := weekdayOf(day)
		if !ok {
			return time.Time{}, false
		}
		ahead := (int(wd) - int(now.Weekday()) + 7) % 7
		if at := on(y, m, d+ahead); at.After(now) {
			return at, true
		}
		return on(y, m, d+7), true
	}
}

// parseClock reads "15:30", "3pm" and "3:30pm". A bare "15" is not a time: it
// could as well be a number of minutes.
func parseClock(s string) (hour, minute int, ok bool) {
	m := clockRe.FindStringSubmatch(s)
	if m == nil || m[2] == "" && m[3] == "" {
		return 0, 0, false
	}
	hour, _ = strconv.Atoi(m[1])
	minute, _ = strconv.Atoi(m[2])
	if m[3] != "" {
		if hour < 1 || hour > 12 {
			return 0, 0, false
		}
		hour %= 12
		if m[3] == "pm" {
			hour += 12
		}
	}
	return hour, minute, hour < 24 && minute < 60
}

// CleanNote makes a note safe to quote in a conversation later: one line,
// without invisible characters, without the quotes that would end the quotation
// and without the brackets that could pass for a tag of Claude Code's own. It
// reports whether the note was cut to MaxNote.
func CleanNote(s string) (note string, cut bool) {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case r == utf8.RuneError, unicode.IsControl(r), unicode.In(r, unicode.Cf, unicode.Co, unicode.Zl, unicode.Zp):
			return -1
		case r == '"', r == '\u201c', r == '\u201d', r == '\u201e':
			return '\''
		case r == '<':
			return '('
		case r == '>':
			return ')'
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > MaxNote {
		return strings.TrimSpace(string(r[:MaxNote])) + "...", true
	}
	return s, false
}
