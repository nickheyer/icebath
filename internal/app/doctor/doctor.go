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

// Registers the checks of the terminal app: its saved shortcuts, the leader key among them, the notifications of the desktop its terminal
// shows, the images its terminals draw, and the keys its terminal gives it
func Register(host *doctor.Doctor) {
	host.Register(checks{})
	// The terminal icebath runs in, which /terminal-setup sets up (terminal.go)
	host.Register(terminals{})
}

func (checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "app.keys", Title: "Shortcuts", Area: doctor.AreaSettings, Order: 70, Run: shortcuts},
		{Name: "app.notify", Title: "Notifications of the terminal", Area: doctor.AreaSystem, Order: 70, Run: notifications},
		// What images the terminals draw and why (graphics.go)
		{Name: "app.graphics", Title: "Images of the terminal", Area: doctor.AreaSystem, Order: 71, Run: graphics}}
}

// Whether every saved shortcut of the app can be used, the leader key above all: unbound, every key after it is out of reach; a saved
// shortcut the keys refuse is left out by the app, which says so in its log alone
func shortcuts(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	bound, refused, _, err := app.Shortcuts(cfg)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The saved shortcuts can't be read", Detail: doctor.Said(err),
			Fix: "Put back every key with /keys reset, or let the doctor repair it.", Key: "unread", Repair: forget(cfg, "")}}, nil
	}
	var findings []doctor.Finding
	for _, r := range refused {
		action, known := bound.Action(r.Action)
		name := r.Action
		if known {
			name = action.LabelText()
		}
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "A saved shortcut of " + name + " is left out",
			Detail: strings.TrimSuffix(r.Why, "."), Fix: "Give it another key in Shortcuts (/keys), or let the doctor put back its default.",
			Key: "refused:" + r.Action, Repair: forget(cfg, r.Action)})
	}
	lead := bound.Display(keys.LeaderID)
	if lead == "" {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "The leader key has no key, so no key after it can be reached",
			Fix: "Give it a key in Shortcuts (/keys leader), or let the doctor put back ctrl+x.", Key: "leader", Repair: forget(cfg, keys.LeaderID)})
	}
	if len(findings) > 0 {
		return findings, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Every saved shortcut can be used", Detail: "The leader is " + lead}}, nil
}

// Repair that puts back the default keys of the action, of every action for none, by dropping what the settings keep of them
func forget(cfg *config.Config, action string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		if action == "" {
			return "Every key is back to its default.", cfg.Set(appconfig.Keys, nil)
		}
		return "The default keys of " + action + " are back.", cfg.SetNamed(appconfig.Keys, nil, action)
	}
}
