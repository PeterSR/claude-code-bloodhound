package selfheal

import (
	"os"
	"strings"
	"testing"

	"github.com/PeterSR/claude-code-bloodhound/internal/usage"
)

const (
	panelTop     = "Settings  Status   Config   Usage   Stats\r\n\r\n"
	panelSession = "Current session\r\n  ████  16% used\r\n  Resets 2am (Europe/Copenhagen)\r\n\r\n"
	panelWeek    = "Current week (all models)\r\n  ██████  61% used\r\n  Resets Nov 6, 12am (Europe/Copenhagen)\r\n"
	provenAbsent = `(?s)Settings\s*Status\s*Config\s*Usage\s*Stats[^%]*Current\s*week`
)

// rules are two of the panel's fields, each with the given optional_if.
func rules(sessionOptionalIf, weekOptionalIf string) []FieldRule {
	return []FieldRule{
		{Name: "session_pct", Type: "int", Regex: `Current\s*session[^%]*?(\d+)\s*%\s*used`, Group: 1, Required: true, OptionalIf: sessionOptionalIf},
		{Name: "week_pct", Type: "int", Regex: `Current\s*week[^%]*?(\d+)\s*%\s*used`, Group: 1, Required: true, OptionalIf: weekOptionalIf},
	}
}

func TestSaveExtractor_OptionalIfMustProveAbsence(t *testing.T) {
	for name, tc := range map[string]struct {
		panel  string
		fields []FieldRule
		ok     bool
	}{
		"session on the panel, sound rule":      {panelTop + panelSession + panelWeek, rules(provenAbsent, ""), true},
		"no session, sound rule":                {panelTop + panelWeek, rules(provenAbsent, ""), true},
		"no session, no rule":                   {panelTop + panelWeek, rules("", ""), false},
		"session on the panel, too broad":       {panelTop + panelSession + panelWeek, rules(`Current\s*week`, ""), false},
		"no session, matches a cut panel too":   {panelTop + panelWeek, rules(`Current\s*week`, ""), false},
		"no session, ignores other gauges":      {panelTop + panelWeek, rules(`(?s)Settings.*Current\s*week`, ""), false},
		"no session, matches anything":          {panelTop + panelWeek, rules(`x*`, ""), false},
		"the weekly window can never be absent": {panelTop + panelSession + panelWeek, rules("", provenAbsent), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("HOME", t.TempDir())
			t.Setenv("LOCALAPPDATA", t.TempDir())
			s := &Session{required: []string{"session_pct", "week_pct"}}
			s.buf.WriteString(tc.panel)
			if grid := s.renderGrid(); !strings.Contains(grid, "61%") {
				t.Fatalf("the panel did not render: %q", grid)
			}
			res := s.SaveExtractor(SaveExtractorRequest{Fields: tc.fields})
			if res.Ok != tc.ok {
				t.Errorf("ok=%v, want %v (%+v)", res.Ok, tc.ok, res)
			}
			path, _, err := usage.ExtractorPaths()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(path); (err == nil) != tc.ok {
				t.Errorf("file saved: %v, want %v", err == nil, tc.ok)
			}
		})
	}
}

func TestSaveExtractor_RequiredFieldsMustBeSavedAsRequired(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("LOCALAPPDATA", t.TempDir())
	s := &Session{required: []string{"session_pct", "week_pct"}}
	s.buf.WriteString(panelTop + panelSession + panelWeek)
	fields := rules("", "")
	fields[0].Required = false
	if res := s.SaveExtractor(SaveExtractorRequest{Fields: fields}); res.Ok {
		t.Error("session_pct was saved as not required")
	}
}
