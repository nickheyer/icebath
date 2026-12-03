// The words of the switches of the terminal app: what each word typed after the slash word of a switch makes of the value it holds, the
// values each takes, and the spinner each busy indicator turns
package toggle

import (
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Turns a switch on or off by the word typed after its slash word: nothing and toggle turn it over, on and off say which, as alpha's
// switches take them; false for any other word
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

// Words alpha's /mouse takes for each tracking of the mouse: on and its kin for every move, the clicks and the wheel alone for the others,
// which a terminal reports as one mode
var mouseWords = map[string]string{"all": wm.MouseAll, "any": wm.MouseAll, "full": wm.MouseAll, "on": wm.MouseAll, "button": wm.MouseClicks,
	"buttons": wm.MouseClicks, "click": wm.MouseClicks, "clicks": wm.MouseClicks, "scroll": wm.MouseClicks, "wheel": wm.MouseClicks,
	"off": wm.MouseOff}

// Words /mouse offers, in the order its usage names them
var MouseWords = []string{"on", "off", "toggle", "wheel", "buttons", "all"}

// Tracking of the mouse the word asks for: nothing and toggle turn it off, or to every move when it is off; false for a word /mouse does
// not take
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

// Where the status line of a window sits: as dials on the bar at the top of the terminal, on the bottom edge of the window's own frame, or
// nowhere
const (
	StatusTop    = "top"
	StatusBottom = "bottom"
	StatusOff    = "off"
)

// Words /statusbar offers
var StatusWords = []string{"on", "off", "top", "bottom", "toggle"}

// Place of the status line the word asks for, as alpha's /statusbar takes it: nothing and toggle turn it off, or on at the top when it is
// off; on is the top; false for a word it does not take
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

// How close the transcript of a window is set: a blank row between its parts and inside them, between its parts alone, or none at all
const (
	DensityComfortable = "comfortable"
	DensityCompact     = "compact"
	DensityDense       = "dense"
)

// Densities from the most room to the least
var Densities = []string{DensityComfortable, DensityCompact, DensityDense}

// Density the word asks for, as alpha's /density takes it: nothing and toggle go from comfortable to compact and from any other back,
// on is compact, off comfortable, and a density by its name; false for a word it does not take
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

// Which tool calls get a line in a transcript: none, one when the tool changes, every call, or every call open with all it was given and
// all it answered
const (
	ProgressOff     = "off"
	ProgressNew     = "new"
	ProgressAll     = "all"
	ProgressVerbose = "verbose"
)

// Tool lines in the order /verbose goes through them
var Progresses = []string{ProgressOff, ProgressNew, ProgressAll, ProgressVerbose}

// Tool lines the word asks for: nothing goes on to the next of them, after verbose back to off, as alpha's /verbose does, and one by its
// name; false for a word it does not take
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

// How much of the agent's work a transcript shows, alpha's detail levels: replies alone, each call a folded line, calls and reasoning
// open, every call with its whole input and output; custom once its parts were set one by one
const (
	DetailMinimal    = "minimal"
	DetailNormal     = "normal"
	DetailDetailed   = "detailed"
	DetailEverything = "everything"
	DetailCustom     = "custom"
)

// Detail levels /detail takes, the least shown first
var Details = []string{DetailMinimal, DetailNormal, DetailDetailed, DetailEverything}

// How the reasoning of a transcript shows: not at all, folded to a line, or open
const (
	FoldHidden = "hidden"
	FoldFolded = "folded"
	FoldOpen   = "open"
	// FoldDetail folds the parts by the detail level.
	FoldDetail = "detail"
)

// Word after /detail that keeps the level to the session it was typed in rather than the profile's settings
const SessionScope = "--session"

// What a detail level sets: the tool lines, how reasoning shows, and whether calls and their results open
type Preset struct {
	Progress, Reasoning string
	Open                bool
}

// Parts each detail level sets, alpha's presets
var presets = map[string]Preset{
	DetailMinimal:    {Progress: ProgressOff, Reasoning: FoldHidden},
	DetailNormal:     {Progress: ProgressAll, Reasoning: FoldFolded},
	DetailDetailed:   {Progress: ProgressAll, Reasoning: FoldOpen, Open: true},
	DetailEverything: {Progress: ProgressVerbose, Reasoning: FoldOpen, Open: true},
}

// Parts the detail level sets, false for custom and any other word
func Of(level string) (Preset, bool) {
	preset, ok := presets[level]
	return preset, ok
}

// Detail level the parts spell, custom when they spell none
func Level(parts Preset) string {
	for _, level := range Details {
		if presets[level] == parts {
			return level
		}
	}
	return DetailCustom
}

// Level and scope the words after /detail ask for: a level by its name, or none to say the one in force, and --session for this session alone,
// in either order; false for any other word or a second level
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

// Busy indicators: the braille wheel of the style worn, the phases of the moon, or plain strokes
const (
	IndicatorUnicode = "unicode"
	IndicatorEmoji   = "emoji"
	IndicatorASCII   = "ascii"
)

// Busy indicators /indicator takes
var Indicators = []string{IndicatorUnicode, IndicatorEmoji, IndicatorASCII}

// Busy indicator the word asks for: nothing goes on to the next, and one by its name; false for any other word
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

// Frames a spinner turns through for the busy indicator, nil for the wheel of the style worn: the moon's phases each held for two
// frames, as alpha turns them at half the pace, and four strokes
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
