package usage

import (
	"testing"
	"time"

	multiaccount "github.com/PeterSR/claude-code-multi-account-spec/go"
)

func TestPublish_IsWhatOtherToolsRead(t *testing.T) {
	home := t.TempDir()
	for _, k := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME"} {
		t.Setenv(k, home)
	}
	reset := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	body := `{"five_hour": {"utilization": 100, "utilization_precise": 99.1, "resets_at": "` + reset + `"},
	  "seven_day": {"utilization": 61, "resets_at": "` + reset + `"},
	  "seven_day_opus": null,
	  "limits": [
	    {"kind": "session", "percent": 100, "percent_precise": 99.1, "resets_at": "` + reset + `", "scope": null},
	    {"kind": "weekly_scoped", "percent": 12, "resets_at": "` + reset + `", "scope": {"model": {}, "surface": null}, "scope_key": "fable"},
	    {"kind": "weekly_scoped", "percent": 90, "scope": {"surface": "web"}, "scope_key": "x"},
	    {"kind": "weekly_all", "percent": 61, "resets_at": "", "scope_key": ""},
	    {"percent": 1}, 7]}`
	res := Result{OK: true, Source: SourceAPI, FetchedAt: time.Now(), Raw: body, RawFull: body}

	r, ok := Report(res)
	if !ok || len(r.Windows) != 2 || *r.Windows["five_hour"].Utilization != 99.1 || *r.Windows["seven_day"].Utilization != 61 {
		t.Fatalf("ok=%v windows=%+v", ok, r.Windows)
	}
	if len(r.Limits) != 3 || r.Limits[2].ResetsAt != nil || r.Limits[2].ScopeKey != nil || *r.Limits[0].Percent != 99.1 || r.Limits[1].ScopeKey == nil || *r.Limits[1].ScopeKey != "fable" {
		t.Errorf("limits: %+v", r.Limits)
	}
	if err := Publish("acc", "org", res); err != nil {
		t.Fatal(err)
	}
	// the library accepted it, so a second one is accepted as well
	in, err := multiaccount.FromProcess()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := multiaccount.PublishUsage(in, multiaccount.Login{AccountUUID: "acc", OrganizationUUID: "org"}, r); err != nil {
		t.Error(err)
	}

	panel := res
	panel.Source = SourcePTY
	failed := res
	failed.OK = false
	for name, bad := range map[string]Result{"panel": panel, "failed": failed} {
		if _, ok := Report(bad); ok {
			t.Errorf("%s reading was reported", name)
		}
	}
	if err := Publish("dir:/x", "", res); err != nil {
		t.Errorf("an account without a login is skipped: %v", err)
	}
}
