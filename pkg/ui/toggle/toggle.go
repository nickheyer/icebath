// Package toggle parses slash-command arguments for UI display switches and returns spinner frames.
package toggle

import (
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/display"
)

// Flag parses a boolean switch argument (empty or "toggle" flips now; "on"/"off" synonyms set it).
func Flag(word string, now bool) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(word)) {
	case "", "toggle":
		return !now, true
	case "on", "yes", "true", "show":
		return true, true
	case "off", "no", "false", "hide":
		return false, true
	}
	return now, false
}

// mouseWords maps /mouse arguments to display mouse-tracking modes.
var mouseWords = map[string]string{"all": display.MouseAll, "any": display.MouseAll, "full": display.MouseAll, "on": display.MouseAll,
	"button": display.MouseClicks, "buttons": display.MouseClicks, "click": display.MouseClicks, "clicks": display.MouseClicks,
	"scroll": display.MouseClicks, "wheel": display.MouseClicks, "off": display.MouseOff}

// MouseWords lists the accepted /mouse argument completions.
var MouseWords = []string{"on", "off", "toggle", "wheel", "buttons", "all"}

// Mouse parses a /mouse argument, toggling between MouseAll and MouseOff when empty or "toggle".
func Mouse(word, now string) (string, bool) {
	word = strings.ToLower(strings.TrimSpace(word))
	if word == "" || word == "toggle" {
		if now == display.MouseOff {
			return display.MouseAll, true
		}
		return display.MouseOff, true
	}
	next, ok := mouseWords[word]
	if !ok {
		return now, false
	}
	return next, true
}

// StatusWords lists the accepted /statusbar argument completions.
var StatusWords = []string{"on", "off", "top", "bottom", "toggle"}

// StatusBar parses a /statusbar argument, toggling between StatusTop and StatusOff when empty or "toggle".
func StatusBar(word, now string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(word)) {
	case "", "toggle":
		if now == display.StatusOff {
			return display.StatusTop, true
		}
		return display.StatusOff, true
	case "on", "top":
		return display.StatusTop, true
	case "bottom":
		return display.StatusBottom, true
	case "off":
		return display.StatusOff, true
	}
	return now, false
}

// Density parses a /density argument, toggling between DensityCompact and DensityComfortable.
func Density(word, now string) (string, bool) {
	switch word = strings.ToLower(strings.TrimSpace(word)); word {
	case "", "toggle":
		if now == display.DensityComfortable || now == "" {
			return display.DensityCompact, true
		}
		return display.DensityComfortable, true
	case "on":
		return display.DensityCompact, true
	case "off":
		return display.DensityComfortable, true
	}
	if slices.Contains(display.Densities, word) {
		return word, true
	}
	return now, false
}

// Progress parses a /verbose argument, cycling through display.Progresses when empty.
func Progress(word, now string) (string, bool) {
	word = strings.ToLower(strings.TrimSpace(word))
	if word == "" {
		return display.Progresses[(slices.Index(display.Progresses, now)+1)%len(display.Progresses)], true
	}
	if slices.Contains(display.Progresses, word) {
		return word, true
	}
	return now, false
}

// SessionScope is the /detail flag that restricts the setting to the current session.
const SessionScope = "--session"

// Detail parses /detail arguments into a level name and --session flag.
func Detail(words string) (level string, session, ok bool) {
	for _, word := range strings.Fields(strings.ToLower(words)) {
		switch {
		case word == SessionScope:
			session = true
		case level == "" && slices.Contains(display.Details, word):
			level = word
		default:
			return "", false, false
		}
	}
	return level, session, true
}

// Indicator parses an indicator argument, cycling through display.Indicators when empty.
func Indicator(word, now string) (string, bool) {
	word = strings.ToLower(strings.TrimSpace(word))
	if word == "" {
		return display.Indicators[(slices.Index(display.Indicators, now)+1)%len(display.Indicators)], true
	}
	if slices.Contains(display.Indicators, word) {
		return word, true
	}
	return now, false
}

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
