package usage

import (
	"strings"
	"testing"
	"time"
)

// fakePanel mirrors the real TUI's run-together-text + zero-whitespace-after-Resets
// shape. Real samples never appear in tracked tests.
const fakePanel = `
Currentsession
████████                                          16%used
Resets2am(America/Los_Angeles)

Currentweek(allmodels)
██████████████████████████████▌                   61%used
ResetsMay1,1am(America/Los_Angeles)

Currentweek(Sonnetonly)
                                                    0%used
ResetsMay1,1am(America/Los_Angeles)
`

func loadDefault(t *testing.T) *Extractor {
	t.Helper()
	ex, err := ParseExtractor(defaultExtractorJSON)
	if err != nil {
		t.Fatalf("parse default extractor: %v", err)
	}
	return ex
}

func TestDefaultExtractor_RequiredFieldsExtract(t *testing.T) {
	ex := loadDefault(t)
	out := ex.Apply(fakePanel)
	if len(out.Missing) != 0 {
		t.Fatalf("required fields missing: %v", out.Missing)
	}
	if got := out.Values["session_pct"]; got != 16 {
		t.Errorf("session_pct: want 16, got %v (%T)", got, got)
	}
	if got := out.Values["week_pct"]; got != 61 {
		t.Errorf("week_pct: want 61, got %v (%T)", got, got)
	}
}

func TestDefaultExtractor_OptionalResets(t *testing.T) {
	ex := loadDefault(t)
	out := ex.Apply(fakePanel)
	if got, _ := out.Values["session_reset"].(string); got != "2am" {
		t.Errorf("session_reset: want %q, got %q", "2am", got)
	}
	if got, _ := out.Values["week_reset"].(string); got != "May1,1am" {
		t.Errorf("week_reset: want %q, got %q", "May1,1am", got)
	}
}

func TestDefaultExtractor_OptionalResetTZs(t *testing.T) {
	ex := loadDefault(t)
	out := ex.Apply(fakePanel)
	if got, _ := out.Values["session_reset_tz"].(string); got != "America/Los_Angeles" {
		t.Errorf("session_reset_tz: want %q, got %q", "America/Los_Angeles", got)
	}
	if got, _ := out.Values["week_reset_tz"].(string); got != "America/Los_Angeles" {
		t.Errorf("week_reset_tz: want %q, got %q", "America/Los_Angeles", got)
	}
}

func TestDefaultExtractor_PicksWeekAllNotPerModel(t *testing.T) {
	ex := loadDefault(t)
	out := ex.Apply(fakePanel)
	// The third bucket (Sonnet-only) is at 0%; if our regex grabbed that
	// instead of the all-models 61% line, the test catches it.
	if got := out.Values["week_pct"]; got != 61 {
		t.Errorf("week_pct picked the wrong bucket; got %v", got)
	}
}

func TestExtractorValidate_RejectsUnknownVersion(t *testing.T) {
	ex := &Extractor{Version: 999, Fields: []FieldRule{{
		Name: "x", Type: "int", Regex: ".", Group: 0, Required: false,
	}}}
	if err := ex.Validate(); err == nil {
		t.Fatal("expected version error")
	}
}

func TestExtractorValidate_RejectsBadRegex(t *testing.T) {
	ex := &Extractor{Version: ExtractorVersion, Fields: []FieldRule{{
		Name: "x", Type: "int", Regex: "(", Group: 0,
	}}}
	if err := ex.Validate(); err == nil || !strings.Contains(err.Error(), "regex compile") {
		t.Fatalf("expected regex error, got %v", err)
	}
}

func TestExtractorValidate_RejectsGroupOutOfRange(t *testing.T) {
	ex := &Extractor{Version: ExtractorVersion, Fields: []FieldRule{{
		Name: "x", Type: "int", Regex: "abc", Group: 1,
	}}}
	if err := ex.Validate(); err == nil {
		t.Fatal("expected group error")
	}
}

func TestExtractorValidate_RejectsDuplicateNames(t *testing.T) {
	ex := &Extractor{Version: ExtractorVersion, Fields: []FieldRule{
		{Name: "x", Type: "int", Regex: "(\\d+)", Group: 1},
		{Name: "x", Type: "int", Regex: "(\\d+)", Group: 1},
	}}
	if err := ex.Validate(); err == nil {
		t.Fatal("expected duplicate-name error")
	}
}

func TestApply_RequiredMissing(t *testing.T) {
	ex := &Extractor{Version: ExtractorVersion, Fields: []FieldRule{
		{Name: "needed", Type: "int", Regex: `(\d+)\s*foo`, Group: 1, Required: true},
	}}
	if err := ex.Validate(); err != nil {
		t.Fatal(err)
	}
	out := ex.Apply("nothing here")
	if len(out.Missing) != 1 || out.Missing[0] != "needed" {
		t.Fatalf("Missing: want [needed], got %v", out.Missing)
	}
}

func TestStripANSI(t *testing.T) {
	in := []byte("\x1b[31mhello\x1b[0m\x1b7world\x1b8")
	got := stripANSI(in)
	if got != "helloworld" {
		t.Errorf("stripANSI: want %q, got %q", "helloworld", got)
	}
}

func TestParseReset_TimeOnly_NearestFuture_UTC(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	got, ok := ParseReset("2am", "UTC", now)
	if !ok {
		t.Fatal("ParseReset(2am) returned ok=false")
	}
	want := time.Date(2026, 5, 2, 2, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("ParseReset(2am UTC): want %s, got %s", want, got)
	}
}

func TestParseReset_TimeOnly_TZShiftsResultUTC(t *testing.T) {
	// 10:50am America/Los_Angeles during PDT (UTC-7) is 17:50 UTC.
	// "now" is set 17:00 UTC = 10:00 PDT, so the reset is later today.
	now := time.Date(2026, 4, 29, 17, 0, 0, 0, time.UTC)
	got, ok := ParseReset("10:50am", "America/Los_Angeles", now)
	if !ok {
		t.Fatal("ok=false")
	}
	want := time.Date(2026, 4, 29, 17, 50, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("PDT 10:50am: want UTC %s, got %s", want, got)
	}
}

func TestParseReset_DateAndTime_TZ(t *testing.T) {
	// May 1, 1am America/Los_Angeles during PDT = May 1, 08:00 UTC.
	now := time.Date(2026, 4, 28, 12, 0, 0, 0, time.UTC)
	got, ok := ParseReset("May1,1am", "America/Los_Angeles", now)
	if !ok {
		t.Fatal("ok=false")
	}
	want := time.Date(2026, 5, 1, 8, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("PDT May 1 1am: want UTC %s, got %s", want, got)
	}
}

func TestParseReset_PastBecomesNextOccurrence(t *testing.T) {
	// 1am UTC, server clock 2pm UTC same day -> next 1am is tomorrow.
	now := time.Date(2026, 4, 28, 14, 0, 0, 0, time.UTC)
	got, ok := ParseReset("1am", "UTC", now)
	if !ok {
		t.Fatal("ok=false")
	}
	want := time.Date(2026, 4, 29, 1, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("ParseReset(1am at 2pm UTC): want %s, got %s", want, got)
	}
}

func TestParseReset_EmptyTZFallsBackToNowLocation(t *testing.T) {
	// With UTC-clocked "now" and empty TZ, fallback is loc=UTC.
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	got, ok := ParseReset("2am", "", now)
	if !ok {
		t.Fatal("ok=false")
	}
	want := time.Date(2026, 5, 2, 2, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("ParseReset(2am, empty tz, UTC now): want %s, got %s", want, got)
	}
}

func TestParseReset_BadTZFallsBackToNowLocation(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	got, ok := ParseReset("2am", "Pluto/Cydonia", now)
	if !ok {
		t.Fatal("ok=false")
	}
	want := time.Date(2026, 5, 2, 2, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("bad TZ should fall back: want %s, got %s", want, got)
	}
}

func TestParseReset_Empty(t *testing.T) {
	if _, ok := ParseReset("", "America/Los_Angeles", time.Now()); ok {
		t.Error("ParseReset(\"\"): want ok=false")
	}
}

func TestParseReset_Garbage(t *testing.T) {
	if _, ok := ParseReset("not a time", "America/Los_Angeles", time.Now()); ok {
		t.Error("ParseReset garbage: want ok=false")
	}
}

// TestPanelCaptured_SeparatesCaptureFailureFromExtractorDrift pins the
// distinction the daemon gates self-heal on. The "Refreshing…" body is the
// real shape of a capture that timed out while /usage was still loading:
// it is what the panel looks like before its data arrives, and it is the
// case that must NOT trigger a retrain, because no extractor can pull
// percentages off a screen that has none.
func TestPanelCaptured_SeparatesCaptureFailureFromExtractorDrift(t *testing.T) {
	tests := []struct {
		name   string
		screen string
		want   bool
	}{
		{
			name: "panel still loading",
			screen: "  Refreshing…\n\n  Esc to cancel\n" +
				"────────────────────────\n❯ \n",
			want: false,
		},
		{
			name:   "empty capture",
			screen: "",
			want:   false,
		},
		{
			name: "panel rendered",
			screen: "  Current session\n  ████      90% used\n" +
				"  Resets 12:40pm (Europe/Copenhagen)\n",
			want: true,
		},
		{
			name: "panel rendered but at zero",
			screen: "  Current session\n  ▏      0% used\n" +
				"  Resets 12:40pm (Europe/Copenhagen)\n",
			want: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := PanelCaptured(tc.screen); got != tc.want {
				t.Errorf("PanelCaptured() = %v, want %v", got, tc.want)
			}
		})
	}
}

// A plan without a 5-hour limit: the panel runs from its tab bar straight to
// the weekly block. Synthetic text, shaped like the real panel.
const fakePanelNoSession = `
❯ /usage
  Settings  Status   Config   Usage   Stats

  Session Code
  Total cost:            $0.0000

  Current week (all models)
  ██████████████████████████████▌                    61% used
  Resets Nov 6, 12am (Europe/Copenhagen)

  Current week (Fable)
                                                     0% used
  Resets Nov 6, 12am (Europe/Copenhagen)
`

func TestDefaultExtractor_NoSessionWindowIsAbsentNotMissing(t *testing.T) {
	out := loadDefault(t).Apply(fakePanelNoSession)
	if len(out.Missing) != 0 {
		t.Fatalf("missing: %v", out.Missing)
	}
	want := []string{"session_pct", "session_reset", "session_reset_tz"}
	if strings.Join(out.Absent, ",") != strings.Join(want, ",") {
		t.Errorf("absent: want %v, got %v", want, out.Absent)
	}
	if got := out.Values["week_pct"]; got != 61 {
		t.Errorf("week_pct: want 61, got %v", got)
	}
}

// A capture that lost the top of the panel lacks the session block too, but
// it proves nothing about the plan, so it must still fail.
func TestDefaultExtractor_TruncatedCaptureStillMissesSession(t *testing.T) {
	cut := fakePanelNoSession[strings.Index(fakePanelNoSession, "  Current week (all"):]
	out := loadDefault(t).Apply(cut)
	if len(out.Absent) != 0 {
		t.Errorf("absent on a truncated capture: %v", out.Absent)
	}
	if len(out.Missing) != 3 {
		t.Errorf("missing: want the three session fields, got %v", out.Missing)
	}
}

// A session block under a new name still has a gauge above the weekly one.
// That is drift for self-heal to fix, not an absent window.
func TestDefaultExtractor_RenamedSessionBlockStillMisses(t *testing.T) {
	renamed := strings.Replace(fakePanelNoSession, "  Current week (all models)",
		"  5-hour window\n  ████    16% used\n  Resets 2am (Europe/Copenhagen)\n\n  Current week (all models)", 1)
	out := loadDefault(t).Apply(renamed)
	if len(out.Absent) != 0 || len(out.Missing) != 3 {
		t.Errorf("absent=%v missing=%v", out.Absent, out.Missing)
	}
}

func TestExtractorValidate_OptionalIfNeedsRequired(t *testing.T) {
	ex := &Extractor{Version: ExtractorVersion, Fields: []FieldRule{
		{Name: "x", Type: "int", Regex: `(\d+)`, Group: 1, OptionalIf: `y`},
	}}
	if err := ex.Validate(); err == nil {
		t.Fatal("optional_if on a non-required field must be refused")
	}
	ex.Fields[0].Required = true
	ex.Fields[0].OptionalIf = `(`
	if err := ex.Validate(); err == nil {
		t.Fatal("a bad optional_if regex must be refused")
	}
}

func TestCheckOptionalIf(t *testing.T) {
	withSession := strings.Replace(fakePanelNoSession, "  Current week (all models)",
		"  Current session\n  ████    16% used\n  Resets 2am (Europe/Copenhagen)\n\n  Current week (all models)", 1)
	def := loadDefault(t)
	for _, grid := range []string{fakePanelNoSession, withSession} {
		if err := def.CheckOptionalIf(grid); err != nil {
			t.Errorf("the bundled rule: %v", err)
		}
	}
	for name, tc := range map[string]struct{ rule, grid string }{
		"field is on the panel": {`Settings`, withSession},
		"matches empty text":    {`x*`, fakePanelNoSession},
		"matches the cut panel": {`Current week`, fakePanelNoSession},
		"ignores other gauges":  {`(?s)Settings.*Current\s*week`, fakePanelNoSession},
		"no weekly block found": {`(?s)Settings[^%]*Weekly limit`, strings.ReplaceAll(fakePanelNoSession, "Current week", "Weekly limit")},
	} {
		ex := &Extractor{Version: ExtractorVersion, Fields: []FieldRule{
			{Name: "session_pct", Type: "int", Regex: `Current session[^%]*?(\d+)% used`, Group: 1, Required: true, OptionalIf: tc.rule},
		}}
		if err := ex.Validate(); err != nil {
			t.Fatal(err)
		}
		if err := ex.CheckOptionalIf(tc.grid); err == nil {
			t.Errorf("%s: %q was accepted", name, tc.rule)
		}
	}
}
