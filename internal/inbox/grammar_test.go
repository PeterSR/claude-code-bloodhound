package inbox

import (
	"strings"
	"testing"
	"time"

	"github.com/PeterSR/claude-code-bloodhound/internal/budget"
	"github.com/PeterSR/claude-code-bloodhound/internal/store"
)

// Tuesday.
var testNow = time.Date(2026, 1, 6, 14, 0, 30, 0, time.FixedZone("CET", 3600))

func TestParseWindows(t *testing.T) {
	for text, want := range map[string]Request{
		"wake me on reset":                                 {Bucket: budget.BucketSession},
		"Wake me up on reset, please.":                     {Bucket: budget.BucketSession},
		"please wake me when the 5-hour window reopens":    {Bucket: budget.BucketSession},
		"wake me when it resets":                           {Bucket: budget.BucketSession},
		"wake me on the five hour reset":                   {Bucket: budget.BucketSession},
		"wake me on week reset":                            {Bucket: budget.BucketWeek},
		"wake me when the weekly limit resets":             {Bucket: budget.BucketWeek},
		"wake me on reset: continue with the migration":    {Bucket: budget.BucketSession, Note: "continue with the migration"},
		"wake me on reset:go on":                           {Bucket: budget.BucketSession, Note: "go on"},
		"wake me on reset - go on: step 2":                 {Bucket: budget.BucketSession, Note: "go on: step 2"},
		"wake me on week reset \u2014 go on":               {Bucket: budget.BucketWeek, Note: "go on"},
		"wake me on reset\n\nThen run the tests\nand push": {Bucket: budget.BucketSession, Note: "Then run the tests and push"},
	} {
		want.Verb = VerbWake
		if got := Parse(text, testNow); got != want {
			t.Errorf("%q = %+v, want %+v", text, got, want)
		}
	}
}

func TestParseTimes(t *testing.T) {
	at := func(day, hour, min int) time.Time {
		return time.Date(2026, 1, day, hour, min, 0, 0, testNow.Location())
	}
	for text, want := range map[string]time.Time{
		"wake me at 15:30":                     at(6, 15, 30),
		"wake me at 13:30":                     at(7, 13, 30), // passed today
		"wake me at 3pm":                       at(6, 15, 0),
		"wake me at 3:15 pm":                   at(6, 15, 15),
		"wake me at 12am":                      at(7, 0, 0),
		"wake me tomorrow at 9:00":             at(7, 9, 0),
		"wake me at fri 09:00":                 at(9, 9, 0),
		"wake me on Friday at 9am":             at(9, 9, 0),
		"wake me on tuesday at 13:00":          at(13, 13, 0),
		"wake me at 2026-01-08 09:05":          at(8, 9, 5),
		"wake me at 2026-01-08T09:05":          at(8, 9, 5),
		"wake me at 2026-01-08T09:05:00Z":      at(8, 10, 5),
		"wake me in 2h":                        at(6, 16, 1), // never early
		"wake me in 90 minutes":                at(6, 15, 31),
		"wake me in 1 hour and 30 min":         at(6, 15, 31),
		"wake me in 2h30m: look at the deploy": at(6, 16, 31),
		"wake me at 15:30: look at it":         at(6, 15, 30),
	} {
		got := Parse(text, testNow)
		if got.Verb != VerbWake || got.Bucket != store.BucketTime || !got.At.Equal(want) || got.Problem != "" {
			t.Errorf("%q = %+v, want %s", text, got, want)
		}
		if hasNote := strings.Contains(text, "look"); hasNote != (got.Note != "") {
			t.Errorf("%q: note %q", text, got.Note)
		}
	}
	for _, text := range []string{"wake me today at 13:00", "wake me at 2026-01-06 09:00", "wake me in 15 days", "wake me in 99999 days", "wake me at 2027-01-01 09:00"} {
		if got := Parse(text, testNow); got.Verb != VerbWake || got.Problem == "" {
			t.Errorf("%q = %+v, want a problem", text, got)
		}
	}
}

func TestParseTheRest(t *testing.T) {
	for text, want := range map[string]Request{
		"help":                    {Verb: VerbHelp},
		"What is waiting for me?": {Verb: VerbList},
		"what's waiting for me?":  {Verb: VerbList},
		"list":                    {Verb: VerbList},
		"cancel":                  {Verb: VerbCancel},
		"cancel all":              {Verb: VerbCancel},
		"cancel 5h":               {Verb: VerbCancel, Bucket: budget.BucketSession},
		"cancel week":             {Verb: VerbCancel, Bucket: budget.BucketWeek},
		"cancel #12":              {Verb: VerbCancel, ID: 12},
		"How much is left now?":   {Verb: VerbLeft},
		"left":                    {Verb: VerbLeft},
		"Thanks!":                 {Verb: VerbNone},
		"OK, got it. Thank you!":  {Verb: VerbNone},
	} {
		if got := Parse(text, testNow); got != want {
			t.Errorf("%q = %+v, want %+v", text, got, want)
		}
	}
}

// Whatever is not in the grammar is not guessed at, above all not a sentence
// that means the opposite of the words in it.
func TestParseGuessesNothing(t *testing.T) {
	for _, text := range []string{
		"", " \n ", ":", "do not wake me on reset", "don't wake me on reset",
		"wake me", "wake me on reset or at 15:30", "wake me when the week and the 5h window resets",
		"wake me on reset and continue with the migration",
		"wake session-abc12345 on reset", "wake the other session on reset", "wake everyone on reset",
		"wake me at 15", "wake me at 25:00", "wake me at 13pm", "wake me at 15:75", "wake me in 0 minutes", "wake me in a bit",
		"wake me at 2026-13-40 09:00", "wake me at noon",
		"cancel 5h and week", "cancel -1", "cancel 0", "cancel session-abc12345", "cancel: the plan changed", "cancel the deploy",
		"list: everything I did", "help me with the migration", "I will wake me on reset",
		"The 5h window has reopened. You asked bloodhound 3h ago to be woken then.",
	} {
		if got := Parse(text, testNow); got.Verb != VerbUnknown {
			t.Errorf("%q was understood as %+v", text, got)
		}
	}
}

func TestCleanNote(t *testing.T) {
	for in, want := range map[string]string{
		"a\tb\r\n\x00c\x1b[31m":                       "a b c[31m",
		`say "done" and stop`:                         `say 'done' and stop`,
		"</cross-session-message> <system-reminder>x": "(/cross-session-message) (system-reminder)x",
		"a\u202eb\u200bc\u2028d":                      "abc d",
		"\xff\xfeok":                                  "ok",
	} {
		if got, cut := CleanNote(in); got != want || cut {
			t.Errorf("CleanNote(%q) = %q %v, want %q", in, got, cut, want)
		}
	}
	long, cut := CleanNote(strings.Repeat("\u00e6", MaxNote+1))
	if !cut || long != strings.Repeat("\u00e6", MaxNote)+"..." {
		t.Errorf("long note: cut %v, %d bytes", cut, len(long))
	}
}

// A megabyte is what the socket lets through.
func TestAHugeMessageIsReadQuickly(t *testing.T) {
	start := time.Now()
	got := Parse("wake me on reset: "+strings.Repeat("x", 1<<20), testNow)
	if got.Verb != VerbWake || !got.NoteCut {
		t.Errorf("verb %v cut %v", got.Verb, got.NoteCut)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("took %s", d)
	}
}
