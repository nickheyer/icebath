package doctor

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/app"
	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
)

type checks struct{}

// Register adds the terminal app checks: the saved shortcuts, including the leader key, the desktop notifications that the terminal shows,
// and the images that the terminals draw. Host terminal configs are never checked or modified proactively.
func Register(host *doctor.Doctor) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "app.keys", Title: "Shortcuts", Area: doctor.AreaSettings, Order: 70, Run: shortcuts},
		{Name: "app.notify", Title: "Terminal notifications", Area: doctor.AreaSystem, Order: 70, Run: notifications},
		// Reports which images each terminal draws and why (graphics.go)
		{Name: "app.graphics", Title: "Terminal images", Area: doctor.AreaSystem, Order: 71, Run: graphics}}
}

// shortcuts checks whether every saved app shortcut can be used, and the leader key most of all: without a leader key, no leader shortcut
// can be reached. The app skips a saved shortcut that the key map refuses and reports the refusal only in its log
func shortcuts(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	bound, refused, _, err := app.Shortcuts(cfg)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The saved shortcuts can't be read", Detail: doctor.Said(err),
			Fix: "Reset every shortcut with /keys reset, or let the doctor repair it.", Key: "unread", Repair: forget(cfg, "")}}, nil
	}
	var findings []doctor.Finding
	for _, r := range refused {
		action, known := bound.Action(r.Action)
		name := r.Action
		if known {
			name = action.LabelText()
		}
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "The saved shortcut for " + name + " is not used",
			Detail: strings.TrimSuffix(r.Why, "."), Fix: "Give it another key in Shortcuts (/keys), or let the doctor restore its default.",
			Key: "refused:" + r.Action, Repair: forget(cfg, r.Action)})
	}
	lead := bound.Display(keys.LeaderID)
	if lead == "" {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "The leader has no key, so leader shortcuts can't be used",
			Fix: "Give it a key in Shortcuts (/keys leader), or let the doctor restore ctrl+x.", Key: "leader", Repair: forget(cfg, keys.LeaderID)})
	}
	if len(findings) > 0 {
		return findings, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Every saved shortcut can be used", Detail: "The leader is " + lead}}, nil
}

// forget returns a repair that restores the default keys for the action by dropping its saved shortcut. An empty action resets every
// saved shortcut
func forget(cfg *config.Config, action string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		if action == "" {
			return "All shortcuts reset to defaults.", cfg.Set(appconfig.Keys, nil)
		}
		return "The shortcut for " + action + " is back to its default.", cfg.SetNamed(appconfig.Keys, nil, action)
	}
}
