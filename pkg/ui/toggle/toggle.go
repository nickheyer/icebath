// Package toggle has the words for the terminal app's switches: the value that each word typed after a switch's slash command sets, the
// words each switch offers, and the spinner frames for each busy indicator. The values themselves are in pkg/display.
package toggle

import (
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/display"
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
var mouseWords = map[string]string{"all": display.MouseAll, "any": display.MouseAll, "full": display.MouseAll, "on": display.MouseAll,
	"button": display.MouseClicks, "buttons": display.MouseClicks, "click": display.MouseClicks, "clicks": display.MouseClicks,
	"scroll": display.MouseClicks, "wheel": display.MouseClicks, "off": display.MouseOff}

// MouseWords has the words that /mouse offers, in its usage order.
var MouseWords = []string{"on", "off", "toggle", "wheel", "buttons", "all"}

// Mouse returns the mouse tracking that the word requests: no word and toggle turn tracking off, or on for every move when it is off. It
// returns false when /mouse does not accept the word.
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

// StatusWords has the words that /statusbar offers.
var StatusWords = []string{"on", "off", "top", "bottom", "toggle"}

// StatusBar returns the status line's position that the word requests, the way alpha's /statusbar reads it: no word and toggle turn the
// status line off, or on at the top when it is off, and on means the top. It returns false when /statusbar does not accept the word.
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

// Density returns the density that the word requests, the way alpha's /density reads it: no word and toggle go from comfortable to
// compact and from any other density back to comfortable, on means compact, off means comfortable, and a density's name selects it. It
// returns false when /density does not accept the word.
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

// Progress returns the tool line setting that the word requests: no word moves to the next setting, and after verbose back to off, like
// alpha's /verbose, and a setting's name selects it. It returns false when /verbose does not accept the word.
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

// SessionScope is the word after /detail that applies the level to the current session instead of the profile's settings.
const SessionScope = "--session"

// Detail returns the level and the scope that the words after /detail request: a level's name, or no level to show the current level, and
// --session to apply it only to this session, in either order. Any other word, or a second level, returns false.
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

// Indicator returns the busy indicator that the word requests: no word moves to the next indicator, and an indicator's name selects it.
// Any other word returns false.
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

// Spinner returns the spinner frames for the busy indicator: the moon's phases, each shown for two frames, because alpha turns them at half
// the pace, or four strokes. It returns nil when the indicator is the current style's wheel.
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
