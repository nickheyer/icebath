package tui

import (
	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/toggle"
)

// Indicate sets the busy indicator for every spinner in the app, in windows and in the bar alike, and applies the style again so the
// spinners pick up the new frames. The unicode indicator uses the wheel from the current style. Indicate returns nil when the indicator is
// unchanged.
func (k *Kit) Indicate(indicator string) tea.Cmd {
	if k.indicator == indicator {
		return nil
	}
	k.indicator = indicator
	return Theme(k.Env.Theme.Name)
}

// Indicator returns the busy indicator that the app spinners use.
func (k *Kit) Indicator() string { return k.indicator }

// indicated returns the style with the busy indicator frames for its spinner. It keeps the style wheel when the indicator uses that wheel.
func indicated(look theme.Theme, indicator string) theme.Theme {
	if frames := toggle.Spinner(indicator); frames != nil {
		look.Glyphs.Spinner = frames
	}
	return look
}
