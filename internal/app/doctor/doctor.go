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

// Register registers terminal diagnostics for shortcuts, notifications, and image rendering. Host terminal configs are never probed or modified proactively.
func Register(host *doctor.Doctor) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []doctor.Check {
	// Each check inspects the local terminal, so a window attached to another server runs them locally
	// when requested (doctor.Check.Window).
	return []doctor.Check{{Name: "app.keys", Title: "Shortcuts", Area: doctor.AreaSettings, Order: 70, Window: true, Run: shortcuts},
		{Name: "app.notify", Title: "Terminal notifications", Area: doctor.AreaSystem, Order: 70, Window: true, Run: notifications},
		// Report terminal image rendering capabilities and fallback reasons (graphics.go).
		{Name: "app.graphics", Title: "Terminal images", Area: doctor.AreaSystem, Order: 71, Window: true, Run: graphics}}
}

// shortcuts validates saved keybindings and ensures a leader key is bound.
func shortcuts(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	bound, refused, _, err := app.Shortcuts(cfg)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Saved shortcuts cannot be read", Detail: doctor.Said(err),
			Fix: "Reset shortcuts with /keys reset or run doctor repair.", Key: "unread", Repair: forget(cfg, "")}}, nil
	}
	var findings []doctor.Finding
	for _, r := range refused {
		action, known := bound.Action(r.Action)
		name := r.Action
		if known {
			name = action.LabelText()
		}
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Saved shortcut for " + name + " is unused",
			Detail: strings.TrimSuffix(r.Why, "."), Fix: "Assign a valid key in Shortcuts (/keys) or run doctor repair to restore the default.",
			Key: "refused:" + r.Action, Repair: forget(cfg, r.Action)})
	}
	lead := bound.Display(keys.LeaderID)
	if lead == "" {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "No leader key is bound, so leader shortcuts are unreachable",
			Fix: "Bind a leader key in Shortcuts (/keys leader) or run doctor repair to restore ctrl+x.", Key: "leader", Repair: forget(cfg, keys.LeaderID)})
	}
	if len(findings) > 0 {
		return findings, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "All saved shortcuts are valid", Detail: "Leader key: " + lead}}, nil
}

// forget returns a repair callback that clears saved bindings for action (or all actions if empty).
func forget(cfg *config.Config, action string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		if action == "" {
			return "All shortcuts reset to defaults.", cfg.Set(appconfig.Keys, nil)
		}
		return "Reset shortcut for " + action + " to default.", cfg.SetNamed(appconfig.Keys, nil, action)
	}
}
