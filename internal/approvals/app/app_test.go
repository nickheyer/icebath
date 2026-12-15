package app

import (
	"slices"
	"testing"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	approvalsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/approvals/v1"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

func choiceTitles(choices []tui.Choice) []string {
	titles := make([]string, len(choices))
	for i, c := range choices {
		titles[i] = c.Title
	}
	return titles
}

func TestSessionPickerHonorsPinnedMode(t *testing.T) {
	pinnedSmart := &page{listed: &approvalsv1.ListResponse{PinnedMode: approvalsconfig.Smart}}
	if got, want := choiceTitles(pinnedSmart.sessionModeChoices()), []string{"Same as profile", "Always", "Smart"}; !slices.Equal(got, want) {
		t.Fatalf("choices with PinnedMode=smart = %v, want %v", got, want)
	}

	pinnedManual := &page{listed: &approvalsv1.ListResponse{PinnedMode: approvalsconfig.Manual}}
	if got, want := choiceTitles(pinnedManual.sessionModeChoices()), []string{"Same as profile", "Always"}; !slices.Equal(got, want) {
		t.Fatalf("choices with PinnedMode=manual = %v, want %v", got, want)
	}

	unpinned := &page{listed: &approvalsv1.ListResponse{PinnedMode: ""}}
	if got, want := choiceTitles(unpinned.sessionModeChoices()), []string{"Same as profile", "Always", "Smart", "Never"}; !slices.Equal(got, want) {
		t.Fatalf("choices with PinnedMode=\"\" = %v, want %v", got, want)
	}
}

func TestSessionPickerReadsTitlesFromModeSetting(t *testing.T) {
	setting := &configv1.Setting{
		Key: approvalsconfig.Mode,
		Options: []*configv1.Option{
			{Value: approvalsconfig.Manual, Title: "Ask each time"},
			{Value: approvalsconfig.Smart, Title: "Reviewed"},
			{Value: approvalsconfig.Off, Title: "Unprompted"},
		},
	}
	choices := sessionModeChoicesOf(modeOptionsOf(setting), approvalsconfig.Smart)
	want := []string{"Same as profile", "Ask each time", "Reviewed"}
	if got := choiceTitles(choices); !slices.Equal(got, want) {
		t.Fatalf("custom setting choices = %v, want %v", got, want)
	}
}

func TestRememberKeyScopesEmptyProfileToActiveProfile(t *testing.T) {
	active := `"alpha"`
	kit := &tui.Kit{Env: &cards.Env{
		Settings: func() map[string]string {
			return map[string]string{profileconfig.Active: active}
		},
	}}
	if got := rememberKey(kit, Screen, ""); got != "approvals:alpha" {
		t.Fatalf("rememberKey(empty, alpha) = %q, want approvals:alpha", got)
	}
	active = `"beta"`
	if got := rememberKey(kit, Screen, ""); got != "approvals:beta" {
		t.Fatalf("rememberKey(empty, beta) = %q, want approvals:beta", got)
	}
	if got := rememberKey(kit, Screen, "gamma"); got != "approvals:gamma" {
		t.Fatalf("rememberKey(gamma) = %q, want approvals:gamma", got)
	}
}

func TestCommandScreenUsageIncludesDefault(t *testing.T) {
	var found bool
	for _, screen := range (screens{}).Screens(nil) {
		if screen.ID == Screen+".command" {
			found = true
			if screen.Usage != "[manual|smart|off|default] [--session]" {
				t.Fatalf("command Usage = %q, want [manual|smart|off|default] [--session]", screen.Usage)
			}
		}
	}
	if !found {
		t.Fatal("approvals.command screen not found")
	}
}
