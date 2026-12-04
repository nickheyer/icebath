package tui

import (
	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/toggle"
)

// Has every spinner of the app, those of the windows and of the bar alike, turn through the frames of the busy indicator, the wheel of the
// style worn for the unicode one. The style is worn again with them
func (k *Kit) Indicate(indicator string) tea.Cmd {
	if k.indicator == indicator {
		return nil
	}
	k.indicator = indicator
	return Theme(k.Env.Theme.Name)
}

// Busy indicator the spinners of the app turn as
func (k *Kit) Indicator() string { return k.indicator }

// The style with the frames of the busy indicator for its spinner, as it is for the wheel of its own
func indicated(look theme.Theme, indicator string) theme.Theme {
	if frames := toggle.Spinner(indicator); frames != nil {
		look.Glyphs.Spinner = frames
	}
	return look
}
