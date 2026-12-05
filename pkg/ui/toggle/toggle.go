// Package toggle has the words for the terminal app's switches: the value that each word typed after a switch's slash command sets, the
// values each switch accepts, and the spinner frames for each busy indicator.
package toggle

import (
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Flag turns a switch on or off by the word typed after its slash command, the way alpha's switches read it: no word and toggle flip it,
// and on and off set it. Any other word returns false.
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

// mouseWords maps the words that alpha's /mouse accepts to mouse tracking modes: on and its synonyms track every move, and the other words
// track only the clicks and the wheel, which a terminal reports as one mode.
var mouseWords = map[string]string{"all": wm.MouseAll, "any": wm.MouseAll, "full": wm.MouseAll, "on": wm.MouseAll, "button": wm.MouseClicks,
	"buttons": wm.MouseClicks, "click": wm.MouseClicks, "clicks": wm.MouseClicks, "scroll": wm.MouseClicks, "wheel": wm.MouseClicks,
	"off": wm.MouseOff}

// MouseWords has the words that /mouse offers, in its usage order.
var MouseWords = []string{"on", "off", "toggle", "wheel", "buttons", "all"}

// Mouse returns the mouse tracking that the word requests: no word and toggle turn tracking off, or on for every move when it is off. It
// returns false when /mouse does not accept the word.
func Mouse(word, now string) (string, bool) {
	word = strings.ToLower(strings.TrimSpace(word))
	if word == "" || word == "toggle" {
		if now == wm.MouseOff {
			return wm.MouseAll, true
		}
		return wm.MouseOff, true
	}
	next, ok := mouseWords[word]
	if !ok {
		return now, false
	}
	return next, true
}

// A window's status line shows as dials on the bar at the top of the terminal, on the bottom edge of the window's frame, or nowhere.
const (
	StatusTop    = "top"
	StatusBottom = "bottom"
	StatusOff    = "off"
)

// StatusWords has the words that /statusbar offers.
var StatusWords = []string{"on", "off", "top", "bottom", "toggle"}

// StatusBar returns the status line's position that the word requests, the way alpha's /statusbar reads it: no word and toggle turn the
// status line off, or on at the top when it is off, and on means the top. It returns false when /statusbar does not accept the word.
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

// A window's transcript density sets a blank row between its parts and inside them, only between its parts, or nowhere.
const (
	DensityComfortable = "comfortable"
	DensityCompact     = "compact"
	DensityDense       = "dense"
)

// Densities has the densities from the roomiest to the tightest.
var Densities = []string{DensityComfortable, DensityCompact, DensityDense}

// Density returns the density that the word requests, the way alpha's /density reads it: no word and toggle go from comfortable to
// compact and from any other density back to comfortable, on means compact, off means comfortable, and a density's name selects it. It
// returns false when /density does not accept the word.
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

// A transcript hides tool calls, shows a line when the tool changes, shows a line per call, or opens every call with its full input and
// output.
const (
	ProgressOff     = "off"
	ProgressNew     = "new"
	ProgressAll     = "all"
	ProgressVerbose = "verbose"
)

// Progresses has the tool line settings in the order that /verbose cycles through them.
var Progresses = []string{ProgressOff, ProgressNew, ProgressAll, ProgressVerbose}

// Progress returns the tool line setting that the word requests: no word moves to the next setting, and after verbose back to off, like
// alpha's /verbose, and a setting's name selects it. It returns false when /verbose does not accept the word.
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

// A transcript's detail level, from alpha's levels, sets how much of the agent's work it shows: only replies, each call as a folded line,
// calls and reasoning open, or every call with its full input and output. The level is custom after its parts were set one by one.
const (
	DetailMinimal    = "minimal"
	DetailNormal     = "normal"
	DetailDetailed   = "detailed"
	DetailEverything = "everything"
	DetailCustom     = "custom"
)

// Details has the levels that /detail accepts, from the least shown to the most.
var Details = []string{DetailMinimal, DetailNormal, DetailDetailed, DetailEverything}

// A transcript's reasoning shows hidden, folded to a line, or open.
const (
	FoldHidden = "hidden"
	FoldFolded = "folded"
	FoldOpen   = "open"
	// FoldDetail folds the parts by the detail level.
	FoldDetail = "detail"
)

// SessionScope is the word after /detail that applies the level to the current session instead of the profile's settings.
const SessionScope = "--session"

// Preset is the set of parts that a detail level sets: the tool lines, the reasoning's display, and whether calls and their results open.
type Preset struct {
	Progress, Reasoning string
	Open                bool
}

// presets has the parts that each detail level sets, from alpha's presets.
var presets = map[string]Preset{
	DetailMinimal:    {Progress: ProgressOff, Reasoning: FoldHidden},
	DetailNormal:     {Progress: ProgressAll, Reasoning: FoldFolded},
	DetailDetailed:   {Progress: ProgressAll, Reasoning: FoldOpen, Open: true},
	DetailEverything: {Progress: ProgressVerbose, Reasoning: FoldOpen, Open: true},
}

// The Of function returns the parts that the detail level sets, and false when the level is custom or any other word.
func Of(level string) (Preset, bool) {
	preset, ok := presets[level]
	return preset, ok
}

// Level returns the detail level that the parts match, and custom when they do not match any level.
func Level(parts Preset) string {
	for _, level := range Details {
		if presets[level] == parts {
			return level
		}
	}
	return DetailCustom
}

// Detail returns the level and the scope that the words after /detail request: a level's name, or no level to show the current level, and
// --session to apply it only to this session, in either order. Any other word, or a second level, returns false.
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

// A busy indicator is the current style's braille wheel, the moon's phases, or plain strokes.
const (
	IndicatorUnicode = "unicode"
	IndicatorEmoji   = "emoji"
	IndicatorASCII   = "ascii"
)

// Indicators has the busy indicators that /indicator accepts.
var Indicators = []string{IndicatorUnicode, IndicatorEmoji, IndicatorASCII}

// Indicator returns the busy indicator that the word requests: no word moves to the next indicator, and an indicator's name selects it.
// Any other word returns false.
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

// Spinner returns the spinner frames for the busy indicator: the moon's phases, each shown for two frames, because alpha turns them at half
// the pace, or four strokes. It returns nil when the indicator is the current style's wheel.
func Spinner(indicator string) []string {
	switch indicator {
	case IndicatorEmoji:
		var frames []string
		for _, phase := range []string{"🌑", "🌒", "🌓", "🌔", "🌕", "🌖", "🌗", "🌘"} {
			frames = append(frames, phase, phase)
		}
		return frames
	case IndicatorASCII:
		return []string{"|", "/", "-", `\`}
	}
	return nil
}
