// Package toggle parses slash-command arguments for UI display switches, words the focus view, and returns spinner frames.
package toggle

import (
	"slices"
	"strconv"
	"strings"
	"sync"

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

// mouseWords maps /mouse arguments to display mouse-tracking modes, built on first use.
var mouseWords = sync.OnceValue(func() map[string]string {
	return map[string]string{"all": display.MouseAll, "any": display.MouseAll, "full": display.MouseAll, "on": display.MouseAll,
		"button": display.MouseClicks, "buttons": display.MouseClicks, "click": display.MouseClicks, "clicks": display.MouseClicks,
		"scroll": display.MouseClicks, "wheel": display.MouseClicks, "off": display.MouseOff}
})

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
	next, ok := mouseWords()[word]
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

// FocusAction is what a /verbose focus argument asks for.
type FocusAction int

const (
	// FocusUsage means the argument was not understood.
	FocusUsage FocusAction = iota
	// FocusSet turns focus view on or off.
	FocusSet
	// FocusStatus reports focus view without changing it.
	FocusStatus
)

// FocusWord is the /verbose argument that introduces the focus view switch.
const FocusWord = "focus"

// FocusWords lists the accepted /verbose focus argument completions.
var FocusWords = []string{"on", "off", "status"}

// FocusProgress is the tool line mode focus view pins, the same mode /verbose off uses, so both hide tool lines the same way.
const FocusProgress = display.ProgressOff

// FocusBadge is the status bar segment shown while focus view is on; it is short because the bar is narrow.
const FocusBadge = "◉ focus"

// focusWord is the action a /verbose focus argument asks for and the state it sets.
type focusWord struct {
	action FocusAction
	on     bool
}

// focusWords maps /verbose focus arguments to their action and target state, built on first use.
var focusWords = sync.OnceValue(func() map[string]focusWord {
	return map[string]focusWord{
		"status": {FocusStatus, false}, "show": {FocusStatus, false}, "?": {FocusStatus, false},
		"on": {FocusSet, true}, "enable": {FocusSet, true}, "enabled": {FocusSet, true}, "true": {FocusSet, true}, "yes": {FocusSet, true},
		"1":   {FocusSet, true},
		"off": {FocusSet, false}, "disable": {FocusSet, false}, "disabled": {FocusSet, false}, "false": {FocusSet, false},
		"no": {FocusSet, false}, "0": {FocusSet, false},
	}
})

// Focus parses a /verbose focus argument given whether focus view is on now: empty or "toggle" flips it, on and off words set it,
// status words report it, and anything else asks for usage.
func Focus(word string, now bool) (FocusAction, bool) {
	word = strings.ToLower(strings.TrimSpace(word))
	if word == "" || word == "toggle" {
		return FocusSet, !now
	}
	if found, ok := focusWords()[word]; ok {
		return found.action, found.on
	}
	return FocusUsage, false
}

// ProgressOf returns mode when it is a known tool line mode and fallback otherwise.
func ProgressOf(mode, fallback string) string {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if slices.Contains(display.Progresses, mode) {
		return mode
	}
	return fallback
}

// Shows reports whether a tool call to tool would get a line in tool line mode, given the tool of the previous line. It mirrors the
// renderer so focus view counts only the lines it really hid: off shows none, and new skips a repeat of the same tool.
func Shows(mode, tool, last string) bool {
	if tool == "" {
		return false
	}
	switch ProgressOf(mode, display.ProgressAll) {
	case display.ProgressNew:
		return tool != last
	case display.ProgressAll, display.ProgressVerbose:
		return true
	}
	return false
}

// Hidden returns the dim line shown after a reply in focus view that says how many tool lines it hid, or "" when it hid none.
func Hidden(count int) string {
	switch {
	case count <= 0:
		return ""
	case count == 1:
		return "1 tool line hidden. Use /verbose focus off to show tool lines."
	}
	return strconv.Itoa(count) + " tool lines hidden. Use /verbose focus off to show tool lines."
}

// FocusSaid describes focus view for /verbose focus status, given the tool line mode turning it off restores.
func FocusSaid(on bool, mode string) string {
	mode = ProgressOf(mode, display.ProgressAll)
	if on {
		return "Focus view is on: only your prompt and the final reply show. /verbose focus off restores tool lines: " + mode + "."
	}
	return "Focus view is off. Tool lines: " + mode + "."
}

// FocusToggled confirms focus view turning on, or off with the tool line mode it restored.
func FocusToggled(on bool, mode string) string {
	if on {
		return "Focus view is on: only your prompt and the final reply show."
	}
	return "Focus view is off. Tool lines: " + ProgressOf(mode, display.ProgressAll) + "."
}
