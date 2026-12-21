package slash

import (
	"context"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/slash/views"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Register adds /settings to registry.
func Register(registry *slash.Registry) {
	command := views.Of("settings", "[@profile] [section or setting key]", "Change how icebath and the agent work", settings)
	command.Aliases = []string{"config", "preferences"}
	command.Values = values
	registry.Register(slash.Commands{command})
}

// values offers the keys of the settings areas and of every setting a person edits.
func values(_ context.Context, ask slash.Ask) []slash.Value {
	if ask.Config == nil {
		return nil
	}
	var out []slash.Value
	for _, section := range ask.Config.Sections() {
		if section.Parent == "" || section.Area {
			out = append(out, slash.Value{Text: section.Key, About: section.Title})
		}
		for _, setting := range section.Settings {
			if !setting.Internal {
				out = append(out, slash.Value{Text: setting.Key, About: setting.Title})
			}
		}
	}
	return out
}

// settings answers with the setting or the section the argument names and asks the client to open it, or lists the settings areas.
func settings(_ context.Context, cfg *config.Config, call *slash.Call, target string) (string, error) {
	if target != "" {
		if _, setting, ok := cfg.Setting(target); ok {
			call.Open(slash.OpenSetting(setting.Key))
			return fmt.Sprintf("%s (%s) is %s. %s", setting.Title, setting.Key, held(cfg, setting), setting.About), nil
		}
		if section, ok := found(cfg, target); ok {
			call.Open(slash.OpenArea(section.Key))
			lines := []string{fmt.Sprintf("%s (%s): %s.", section.Title, section.Key, strs.Filled(section.About, "settings"))}
			for _, setting := range section.Settings {
				if !setting.Internal {
					lines = append(lines, fmt.Sprintf("- %s (%s): %s", setting.Title, setting.Key, held(cfg, setting)))
				}
			}
			return strings.Join(lines, "\n"), nil
		}
		return "", fmt.Errorf("No setting or settings section is named %s. /settings lists the sections.", strs.Typed(target))
	}
	lines := []string{"Settings of profile " + cfg.Profile() + ":"}
	for _, section := range cfg.Sections() {
		if section.Parent == "" || section.Area {
			lines = append(lines, fmt.Sprintf("- %s (%s): %s", section.Title, section.Key, strs.Filled(section.About, "settings")))
		}
	}
	return strings.Join(lines, "\n"), nil
}

// found returns the section target names by key or by title.
func found(cfg *config.Config, target string) (config.Section, bool) {
	if section, ok := cfg.Section(target); ok {
		return section, true
	}
	for _, section := range cfg.Sections() {
		if strings.EqualFold(section.Key, target) || strings.EqualFold(section.Title, target) {
			return section, true
		}
	}
	return config.Section{}, false
}

// held says what a setting holds the way the settings screen shows it (security.Said), and for a secret only whether it is set. The
// value is read as written, so a variable reference is said as typed and never as what it expands to; a table or a list of records is
// said as a count, so no field of an entry is printed, secret or not; and an address, a value or an item of a list, is said without
// its credentials or fragment and with its query but for the value of a parameter that names a credential, and any other text
// without the keys and passwords redact recognizes in it.
func held(cfg *config.Config, setting config.Setting) string {
	if setting.Secret {
		if filled(cfg.Get(setting.Key)) {
			return "set"
		}
		return "not set"
	}
	shown, _ := cfg.Showing(setting, cfg.Written(setting.Key))
	text := security.Said(setting, shown)
	if text == "" {
		return "blank"
	}
	return strs.Line(text)
}

// filled reports whether value holds anything: a non-blank text, a non-empty list or table, or any other value.
func filled(value any) bool {
	switch held := value.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(held) != ""
	case []string:
		return len(held) > 0
	case []any:
		return len(held) > 0
	case map[string]any:
		return len(held) > 0
	}
	return true
}
