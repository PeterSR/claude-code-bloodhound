package inbox

import (
	"fmt"
	"testing"
	"time"
)

// A duration is a list of one number and one unit each. The reproductions of the
// second audit, and more like them: "" is not understood, and changes nothing.
func TestDurationsThatAreNotGuessedAt(t *testing.T) {
	for text, want := range map[string]string{
		"a half hour": "30m", "one half hour": "30m", "half an hour": "30m", "half hour": "30m",
		"an hour and a half": "1h30m", "1 and a half hour": "1h30m", "two and half hours": "2h30m", "1 hour 1 half hour": "1h30m",
		"an hour and a half hour": "1h30m", "1h30": "1h30m", "1h and 30": "1h30m", "0.5h": "30m", "1.5 hours": "1h30m", "2 days and a half": "60h",
		"twenty-five minutes": "25m", "twenty five minutes": "25m", "an hour, 10 minutes": "1h10m", "half an hour and 5 minutes": "35m",
		"2-3 hours": "", "5-10 minutes": "", "2 or 3 hours": "", "1 1/2 hours": "", "twenty 5 minutes": "", "1 2 hours": "", "a 5 minutes": "",
		"-2h": "", "+2h": "", "an hour or two": "", "2h - 3h": "", "2h to 3h": "", "2h: 30m": "", "2h -30m": "", "2h 3h": "", "30m 2h": "", "5m 5m": "",
		"2 30": "", "2h 30 5": "", "2h 75": "", "2h30 minutes ago": "", "an one hour": "", "a": "", "and": "", "2h and": "", "2h30m10": "",
		"~2h": "", "2h?!": "2h", "1.5.5h": "", "hour": "", "1e3 minutes": "", "a day and 5": "", "twenty-twenty minutes": "", "five-ten minutes": "",
		"2h/3h": "", "2h (or so)": "", "half a day": "", "half": "", "1h 30 and": "", "2\u20133 hours": "", "2 \u2013 3 hours": "", "inf hours": "", "nan minutes": "",
	} {
		got := Parse("wake me in "+text, testNow)
		if want == "" {
			if got.Verb != VerbUnknown {
				t.Errorf("%q = %+v, want it not understood", text, got)
			}
			continue
		}
		d, err := time.ParseDuration(want)
		if err != nil {
			t.Fatal(err)
		}
		if at := testNow.Add(d + 30*time.Second); got.Verb != VerbWake || !got.At.Equal(at) {
			t.Errorf("%q = %+v, want %s", text, got, at)
		}
	}
}

// Two numbers next to each other are never one.
func TestNoWakeupFromTwoNumbersInARow(t *testing.T) {
	all := []string{"0", "1", "2", "5", "10", "30", "59", "1.5", "0,5"}
	for w := range numbers {
		all = append(all, w)
	}
	for _, a := range all {
		for _, b := range all {
			if numbers[a] >= 20 && numbers[a] <= 50 && numbers[b] > 0 && numbers[b] < 10 && len(b) > 2 {
				continue // "twenty five" is one
			}
			for _, unit := range []string{"minutes", "hours", "h", "days"} {
				for _, form := range []string{"%s %s %s", "%s-%s %s", "%s  %s%s", "2 days %s %s %s", "%s and %s %s", "%s, %s %s"} {
					text := "wake me in " + fmt.Sprintf(form, a, b, unit)
					if got := Parse(text, testNow); got.Verb != VerbUnknown {
						t.Errorf("%q = %+v", text, got)
					}
				}
			}
		}
	}
}
