// Package toggle holds what the terminal app draws for the display switches: the spinner frames of each busy indicator and the wording of
// focus view.
package toggle

import (
	"strconv"

	"github.com/nickheyer/icebath/v2/pkg/display"
)

// FocusBadge is the status bar segment shown while focus view is on.
const FocusBadge = "◉ focus"

// Spinner returns the animation frames for indicator, or nil to use the active theme's spinner.
func Spinner(indicator string) []string {
	switch indicator {
	case display.IndicatorEmoji:
		var frames []string
		for _, phase := range []string{"🌑", "🌒", "🌓", "🌔", "🌕", "🌖", "🌗", "🌘"} {
			frames = append(frames, phase, phase)
		}
		return frames
	case display.IndicatorASCII:
		return []string{"|", "/", "-", `\`}
	}
	return nil
}

// Shows reports whether a tool call to tool receives a line in mode, given the previous line's tool.
func Shows(mode, tool, last string) bool {
	if tool == "" {
		return false
	}
	switch display.ProgressOf(mode, display.ProgressAll) {
	case display.ProgressNew:
		return tool != last
	case display.ProgressAll, display.ProgressVerbose:
		return true
	}
	return false
}

// Hidden returns the dim line shown after a reply in focus view reporting how many tool lines it hid, or "" when none were hidden.
func Hidden(count int) string {
	switch {
	case count <= 0:
		return ""
	case count == 1:
		return "1 tool line hidden. Use /verbose focus off to show tool lines."
	}
	return strconv.Itoa(count) + " tool lines hidden. Use /verbose focus off to show tool lines."
}
