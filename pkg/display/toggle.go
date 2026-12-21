package display

import (
	"slices"
	"strings"
	"sync"
)

// SessionScope is the /detail flag that restricts the setting to the current session.
const SessionScope = "--session"

// FocusWord is the /verbose argument that introduces the focus view switch.
const FocusWord = "focus"

// FocusProgress is the tool line mode pinned while focus view is active.
const FocusProgress = ProgressOff

// MouseWords lists the accepted argument completions for /mouse.
var MouseWords = []string{"on", "off", "toggle", "wheel", "buttons", "all"}

// StatusWords lists the accepted argument completions for /statusbar.
var StatusWords = []string{"on", "off", "top", "bottom", "toggle"}

// FocusWords lists the accepted argument completions for /verbose focus.
var FocusWords = []string{"on", "off", "status"}

// FocusAction identifies the operation requested by a /verbose focus argument.
type FocusAction int

const (
	// FocusUsage indicates an unrecognized argument requiring usage guidance.
	FocusUsage FocusAction = iota
	// FocusSet requests turning focus view on or off.
	FocusSet
	// FocusStatus requests reporting the current focus view state without changing it.
	FocusStatus
)

// Flag parses a boolean switch argument, toggling now on empty or "toggle" and setting true or false for standard synonyms.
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

// Mouse parses a /mouse argument, toggling between MouseAll and MouseOff when empty or "toggle".
func Mouse(word, now string) (string, bool) {
	word = strings.ToLower(strings.TrimSpace(word))
	if word == "" || word == "toggle" {
		if now == MouseOff {
			return MouseAll, true
		}
		return MouseOff, true
	}
	next, ok := mouseWords()[word]
	if !ok {
		return now, false
	}
	return next, true
}

// StatusBar parses a /statusbar argument, toggling between StatusTop and StatusOff when empty or "toggle".
func StatusBar(word, now string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(word)) {
	case "", "toggle":
		if now == StatusOff {
			return StatusTop, true
		}
		return StatusOff, true
	case "on", "top":
		return StatusTop, true
	case "bottom":
		return StatusBottom, true
	case "off":
		return StatusOff, true
	}
	return now, false
}

// Density parses a /density argument, toggling between DensityCompact and DensityComfortable when empty or "toggle".
func Density(word, now string) (string, bool) {
	switch word = strings.ToLower(strings.TrimSpace(word)); word {
	case "", "toggle":
		if now == DensityComfortable || now == "" {
			return DensityCompact, true
		}
		return DensityComfortable, true
	case "on":
		return DensityCompact, true
	case "off":
		return DensityComfortable, true
	}
	if slices.Contains(Densities, word) {
		return word, true
	}
	return now, false
}

// Progress parses a /verbose argument, cycling through [Progresses] when empty.
func Progress(word, now string) (string, bool) {
	word = strings.ToLower(strings.TrimSpace(word))
	if word == "" {
		return Progresses[(slices.Index(Progresses, now)+1)%len(Progresses)], true
	}
	if slices.Contains(Progresses, word) {
		return word, true
	}
	return now, false
}

// Detail parses /detail arguments into a level name and --session flag.
func Detail(words string) (level string, session, ok bool) {
	for _, word := range strings.Fields(strings.ToLower(words)) {
		switch {
		case word == SessionScope:
			session = true
		case level == "" && slices.Contains(Details, word):
			level = word
		default:
			return "", false, false
		}
	}
	return level, session, true
}

// Indicator parses an indicator argument, cycling through [Indicators] when empty.
func Indicator(word, now string) (string, bool) {
	word = strings.ToLower(strings.TrimSpace(word))
	if word == "" {
		return Indicators[(slices.Index(Indicators, now)+1)%len(Indicators)], true
	}
	if slices.Contains(Indicators, word) {
		return word, true
	}
	return now, false
}

// Focus parses a /verbose focus argument given whether focus view is currently active.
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

// ProgressOf returns mode when it is a known tool progress mode and fallback otherwise.
func ProgressOf(mode, fallback string) string {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if slices.Contains(Progresses, mode) {
		return mode
	}
	return fallback
}

// FocusSaid describes focus view for /verbose focus status, given the tool line mode turning it off restores.
func FocusSaid(on bool, mode string) string {
	mode = ProgressOf(mode, ProgressAll)
	if on {
		return "Focus view is on: only your prompt and the final reply show. /verbose focus off restores tool lines: " + mode + "."
	}
	return "Focus view is off. Tool lines: " + mode + "."
}

// FocusToggled confirms focus view turning on, or turning off with the restored tool line mode.
func FocusToggled(on bool, mode string) string {
	if on {
		return "Focus view is on: only your prompt and the final reply show."
	}
	return "Focus view is off. Tool lines: " + ProgressOf(mode, ProgressAll) + "."
}

// mouseWords maps /mouse arguments to display mouse-tracking modes, built on first use.
var mouseWords = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"all": MouseAll, "any": MouseAll, "full": MouseAll, "on": MouseAll,
		"button": MouseClicks, "buttons": MouseClicks, "click": MouseClicks, "clicks": MouseClicks,
		"scroll": MouseClicks, "wheel": MouseClicks, "off": MouseOff,
	}
})

// focusWord pairs a FocusAction with its target toggle state.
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
