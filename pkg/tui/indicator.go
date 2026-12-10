package tui

import (
	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/toggle"
)

// Indicate updates the spinner indicator style across all windows and the status bar, re-applying the theme if changed.
func (k *Kit) Indicate(indicator string) tea.Cmd {
	if k.indicator == indicator {
		return nil
	}
	k.indicator = indicator
	return Theme(k.Env.Theme.Name)
}

// Indicator returns the active spinner indicator name.
func (k *Kit) Indicator() string { return k.indicator }

// indicated applies the spinner frames for indicator to look, keeping the theme default when no custom frames match.
func indicated(look theme.Theme, indicator string) theme.Theme {
	if frames := toggle.Spinner(indicator); frames != nil {
		look.Glyphs.Spinner = frames
	}
	return look
}
