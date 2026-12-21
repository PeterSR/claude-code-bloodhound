package usage

import (
	"encoding/json"
	"fmt"
	"time"

	multiaccount "github.com/PeterSR/claude-code-multi-account-spec/go"
)

// publishSource names bloodhound in the reports it publishes.
const publishSource = "claude-code-bloodhound"

// reportWindows are the endpoint's windows that a report carries, under the
// endpoint's own names.
var reportWindows = []string{"five_hour", "seven_day", "seven_day_opus", "seven_day_sonnet"}

type reportWindow struct {
	Utilization        *float64 `json:"utilization"`
	UtilizationPrecise *float64 `json:"utilization_precise"`
	ResetsAt           *string  `json:"resets_at"`
}

type reportLimit struct {
	Kind           string   `json:"kind"`
	Percent        *float64 `json:"percent"`
	PercentPrecise *float64 `json:"percent_precise"`
	ResetsAt       *string  `json:"resets_at"`
	ScopeKey       *string  `json:"scope_key"`
	Scope          *struct {
		Surface any `json:"surface"`
	} `json:"scope"`
}

// Report turns an endpoint reading into the usage report of the
// claude-code-multi-account spec. ok is false for a reading that has none: one
// that failed, or one from the panel, whose numbers are rounded and lack the
// limits of single models. A report hides Claude Code's own cache while it is
// the newer of the two, so it must not know less.
func Report(res Result) (report multiaccount.UsageReport, ok bool) {
	if !res.OK || res.Source != SourceAPI {
		return report, false
	}
	var body map[string]json.RawMessage
	if json.Unmarshal([]byte(res.RawFull), &body) != nil {
		return report, false
	}
	// The endpoint rounds up, so the precise number is used when there is one:
	// 99.1 must not read as a limit that has been reached.
	either := func(precise, rounded *float64) *float64 {
		if precise != nil {
			return precise
		}
		return rounded
	}
	// An empty string is no value, and one would make the whole report invalid.
	value := func(s *string) *string {
		if s != nil && *s == "" {
			return nil
		}
		return s
	}
	report = multiaccount.UsageReport{
		Source:    publishSource,
		FetchedAt: res.FetchedAt.UTC().Format(time.RFC3339Nano),
		Windows:   map[string]multiaccount.UsageWindow{},
	}
	for _, name := range reportWindows {
		var w *reportWindow
		if json.Unmarshal(body[name], &w) != nil || w == nil {
			continue
		}
		report.Windows[name] = multiaccount.UsageWindow{
			Utilization: either(w.UtilizationPrecise, w.Utilization), ResetsAt: value(w.ResetsAt),
		}
	}
	var limits []json.RawMessage
	_ = json.Unmarshal(body["limits"], &limits)
	for _, raw := range limits {
		var l reportLimit
		// A limit on one surface says nothing about the account as a whole.
		if json.Unmarshal(raw, &l) != nil || l.Kind == "" || l.Scope != nil && l.Scope.Surface != nil {
			continue
		}
		report.Limits = append(report.Limits, multiaccount.UsageLimit{
			Kind: l.Kind, ScopeKey: value(l.ScopeKey), Percent: either(l.PercentPrecise, l.Percent), ResetsAt: value(l.ResetsAt),
		})
	}
	return report, true
}

// Publish shares a reading with the other tools on this machine that follow
// the claude-code-multi-account spec. Readings without a report, and logins
// without both ids, are left out without an error.
func Publish(accountUUID, orgUUID string, res Result) error {
	report, ok := Report(res)
	if !ok || accountUUID == "" || orgUUID == "" {
		return nil
	}
	in, err := multiaccount.FromProcess()
	if err != nil {
		return fmt.Errorf("publish usage: %w", err)
	}
	login := multiaccount.Login{AccountUUID: accountUUID, OrganizationUUID: orgUUID}
	if _, err := multiaccount.PublishUsage(in, login, report); err != nil {
		return fmt.Errorf("publish usage: %w", err)
	}
	return nil
}
