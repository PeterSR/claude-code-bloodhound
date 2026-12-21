package usage

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// ErrExtractorVersionMismatch is returned by ParseExtractor when the file's
// version doesn't equal ExtractorVersion. Callers (specifically
// LoadExtractor) treat this distinctly from other validation errors so we
// can fall back to the bundled default rather than fail loudly.
var ErrExtractorVersionMismatch = errors.New("extractor version mismatch")

// ExtractorVersion is the on-disk schema version. Bump when the DSL grows
// new primitives or when a new field becomes load-bearing; older extractors
// are refused on load (LoadExtractor falls back to the bundled default and
// emits a self-heal hint).
//
// Bump history:
//
//	v1 — initial: session_pct / week_pct + optional reset strings
//	v2 — added session_reset_tz / week_reset_tz so reset times are parsed
//	     in the user's actual timezone instead of being treated as UTC
//	v3: added optional_if, so a required field can be declared absent
//	     rather than missing when the panel shows it was never there
//	     (the session window, on plans without a 5-hour limit)
const ExtractorVersion = 3

// FieldRule is one named extraction in the DSL. Strictly regex-based so
// the language stays non-Turing-complete and trivially safe to evaluate.
//
// All regexes compile under Go's RE2 (no backreferences, no lookarounds,
// linear-time). Use case-insensitive `(?i)` and DOTALL `(?s)` flags as
// needed for the TUI's cursor-positioned text.
type FieldRule struct {
	Name     string `json:"name"`
	Type     string `json:"type"` // "int" | "string"
	Regex    string `json:"regex"`
	Group    int    `json:"group"` // 0 = whole match, 1 = first capture, ...
	Required bool   `json:"required"`

	// OptionalIf, when set on a required field, is a regex over the whole
	// capture that proves the field is not on this panel at all. A miss
	// while it matches is reported as Absent instead of Missing, so the
	// extraction still succeeds.
	//
	// It has to prove absence, not merely fail to see the field. The
	// session window is the case it exists for: plans without a 5-hour
	// limit render no "Current session" block, but a capture that lost the
	// top of the panel lacks that block too, and so does a panel whose
	// session header was renamed. Both of those must still fail loudly, so
	// the bundled rule only matches a capture that shows the panel from its
	// tab bar down to the weekly block with no gauge in between.
	OptionalIf string `json:"optional_if,omitempty"`
}

// ExtractorSchemaURL is written as the "$schema" of every extractor bloodhound
// saves. Hand-editing a ruleset is the documented fallback when a self-heal
// cannot run, and it is regexes in JSON, which is exactly the kind of file
// worth having an editor check.
const ExtractorSchemaURL = "https://raw.githubusercontent.com/PeterSR/claude-code-bloodhound/main/schema/extractor.schema.json"

// Extractor is a complete ruleset for parsing a /usage panel dump.
type Extractor struct {
	// Schema is a pointer to the JSON Schema for this file, for editors.
	// Never read: an extractor is judged by whether its regexes compile and
	// match, not by whether it validates.
	Schema string `json:"$schema,omitempty"`

	Version     int    `json:"version"`
	GeneratedAt string `json:"generated_at,omitempty"`
	GeneratedBy string `json:"generated_by,omitempty"` // "default" | "claude"

	Fields []FieldRule `json:"fields"`

	compiled []compiledRule
}

type compiledRule struct {
	rule       FieldRule
	re         *regexp.Regexp
	optionalIf *regexp.Regexp // nil when the rule has no optional_if
}

// Validate checks the version, types, and that every regex compiles. Must
// be called before Apply (LoadExtractor / ParseExtractor invoke this).
func (e *Extractor) Validate() error {
	if e.Version != ExtractorVersion {
		return fmt.Errorf("%w: file is v%d, code expects v%d",
			ErrExtractorVersionMismatch, e.Version, ExtractorVersion)
	}
	if len(e.Fields) == 0 {
		return fmt.Errorf("extractor has no fields")
	}
	e.compiled = e.compiled[:0]
	seen := map[string]bool{}
	for i, f := range e.Fields {
		if f.Name == "" {
			return fmt.Errorf("field %d: empty name", i)
		}
		if seen[f.Name] {
			return fmt.Errorf("field %q: duplicate name", f.Name)
		}
		seen[f.Name] = true
		switch f.Type {
		case "int", "string":
		default:
			return fmt.Errorf("field %q: unknown type %q (want int|string)", f.Name, f.Type)
		}
		if f.Group < 0 {
			return fmt.Errorf("field %q: negative group", f.Name)
		}
		re, err := regexp.Compile(f.Regex)
		if err != nil {
			return fmt.Errorf("field %q: regex compile: %w", f.Name, err)
		}
		if f.Group > re.NumSubexp() {
			return fmt.Errorf("field %q: group %d exceeds NumSubexp %d", f.Name, f.Group, re.NumSubexp())
		}
		c := compiledRule{rule: f, re: re}
		if f.OptionalIf != "" {
			if !f.Required {
				return fmt.Errorf("field %q: optional_if on a field that is not required", f.Name)
			}
			if c.optionalIf, err = regexp.Compile(f.OptionalIf); err != nil {
				return fmt.Errorf("field %q: optional_if compile: %w", f.Name, err)
			}
		}
		e.compiled = append(e.compiled, c)
	}
	return nil
}

// Extracted is the result of applying an Extractor to a panel.
type Extracted struct {
	// Values keyed by field name. Type-converted per the rule's `type`.
	Values map[string]any `json:"values"`
	// Missing lists the names of *required* fields that didn't match
	// (or whose match couldn't be type-converted).
	Missing []string `json:"missing,omitempty"`
	// Absent lists required fields that didn't match while their
	// optional_if did: the panel shows the field is not there to read.
	// Unlike Missing, these do not fail the extraction.
	Absent []string `json:"absent,omitempty"`
}

// Apply runs every rule against text and returns the typed values plus the
// list of unmet required fields. Never errors: failures land in Missing,
// or in Absent when the rule's optional_if says the field is not there.
func (e *Extractor) Apply(text string) Extracted {
	out := Extracted{Values: map[string]any{}}
	for _, c := range e.compiled {
		if v, ok := c.value(text); ok {
			out.Values[c.rule.Name] = v
			continue
		}
		switch {
		case !c.rule.Required:
		case c.optionalIf != nil && c.optionalIf.MatchString(text):
			out.Absent = append(out.Absent, c.rule.Name)
		default:
			out.Missing = append(out.Missing, c.rule.Name)
		}
	}
	return out
}

// weekHeading opens the panel's weekly block.
var weekHeading = regexp.MustCompile(`(?i)Current\s*week`)

// renamedSession stands in for a session block under a name nobody has seen.
const renamedSession = "Some other window\n  16% used\n  Resets 2am (Europe/Copenhagen)\n\n"

// CheckOptionalIf refuses an optional_if that would let a field go absent on a
// panel that does not prove it. grid is the capture the rules were written
// against. Apply only consults optional_if when the field itself did not match,
// so a rule that is too broad looks fine today and hides the next redesign.
// Each rule is therefore also tried on what such a redesign would look like.
func (e *Extractor) CheckOptionalIf(grid string) error {
	week := weekHeading.FindStringIndex(grid)
	for _, c := range e.compiled {
		if week == nil && c.rule.Name == "week_pct" {
			week = c.re.FindStringIndex(grid)
		}
	}
	for _, c := range e.compiled {
		if c.optionalIf == nil {
			continue
		}
		if week == nil {
			return fmt.Errorf("field %q: optional_if cannot be checked, because the weekly block was not found", c.rule.Name)
		}
		if _, ok := c.value(grid); ok && c.optionalIf.MatchString(grid) {
			return fmt.Errorf("field %q: optional_if matches this panel although the field is on it", c.rule.Name)
		}
		if c.optionalIf.MatchString("") {
			return fmt.Errorf("field %q: optional_if matches empty text", c.rule.Name)
		}
		if c.optionalIf.MatchString(grid[week[0]:]) {
			return fmt.Errorf("field %q: optional_if matches a capture that lost everything above the weekly block", c.rule.Name)
		}
		if c.optionalIf.MatchString(grid[:week[0]] + renamedSession + grid[week[0]:]) {
			return fmt.Errorf("field %q: optional_if matches a panel with another gauge above the weekly block, which could be this field under a new name", c.rule.Name)
		}
	}
	return nil
}

// value reads one rule's typed value out of text. A non-numeric int or an
// empty string counts as no match.
func (c compiledRule) value(text string) (any, bool) {
	m := c.re.FindStringSubmatch(text)
	if m == nil || c.rule.Group >= len(m) {
		return nil, false
	}
	raw := strings.TrimSpace(m[c.rule.Group])
	switch c.rule.Type {
	case "int":
		v, err := strconv.Atoi(raw)
		if err != nil {
			return nil, false
		}
		return v, true
	case "string":
		if raw == "" {
			return nil, false
		}
		return raw, true
	}
	return nil, false
}

// ParseExtractor unmarshals JSON and validates in one shot.
func ParseExtractor(data []byte) (*Extractor, error) {
	var e Extractor
	if err := json.Unmarshal(data, &e); err != nil {
		return nil, fmt.Errorf("decode extractor: %w", err)
	}
	if err := e.Validate(); err != nil {
		return nil, err
	}
	return &e, nil
}
