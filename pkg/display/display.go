// Package display has the values of the display settings that a server keeps and every client reads: where the status line of a session
// shows, the room a transcript leaves, which tool calls get a line, the detail levels and the parts each level sets, how reasoning and
// each part of a transcript fold, the busy indicator, how much of the mouse a client follows, and which events send a desktop
// notification. Each value is the word that a settings file keeps.
package display

// Where the status line of a session shows: on the bar at the top of the screen, on the bottom edge of its window, or nowhere.
const (
	StatusTop    = "top"
	StatusBottom = "bottom"
	StatusOff    = "off"
)

// A transcript leaves a blank row between its parts and inside them, only between its parts, or nowhere.
const (
	DensityComfortable = "comfortable"
	DensityCompact     = "compact"
	DensityDense       = "dense"
)

// Densities has the densities from the roomiest to the tightest.
var Densities = []string{DensityComfortable, DensityCompact, DensityDense}

// A transcript hides tool calls, shows a line when the tool changes, shows a line per call, or opens every call with its full input and
// output.
const (
	ProgressOff     = "off"
	ProgressNew     = "new"
	ProgressAll     = "all"
	ProgressVerbose = "verbose"
)

// Progresses has the tool line settings from the fewest lines to the most.
var Progresses = []string{ProgressOff, ProgressNew, ProgressAll, ProgressVerbose}

// A detail level sets how much of the agent's work a transcript shows: only replies, each call as a folded line, calls and reasoning open,
// or every call with its full input and output. The level is custom after its parts were set one by one.
const (
	DetailMinimal    = "minimal"
	DetailNormal     = "normal"
	DetailDetailed   = "detailed"
	DetailEverything = "everything"
	DetailCustom     = "custom"
)

// Details has the detail levels that a preset sets, from the least shown to the most.
var Details = []string{DetailMinimal, DetailNormal, DetailDetailed, DetailEverything}

// Reasoning and each part of a transcript show hidden, folded to a line, or open.
const (
	FoldHidden = "hidden"
	FoldFolded = "folded"
	FoldOpen   = "open"
	// FoldDetail folds the parts by the detail level.
	FoldDetail = "detail"
)

// Parts is what a detail level sets: the tool lines, how reasoning shows, and whether calls and their results open.
type Parts struct {
	Progress, Reasoning string
	Open                bool
}

// presets has the parts that each detail level sets.
var presets = map[string]Parts{
	DetailMinimal:    {Progress: ProgressOff, Reasoning: FoldHidden},
	DetailNormal:     {Progress: ProgressAll, Reasoning: FoldFolded},
	DetailDetailed:   {Progress: ProgressAll, Reasoning: FoldOpen, Open: true},
	DetailEverything: {Progress: ProgressVerbose, Reasoning: FoldOpen, Open: true},
}

// Preset returns the parts that the detail level sets, and false when the level is custom or any other word.
func Preset(level string) (Parts, bool) {
	parts, ok := presets[level]
	return parts, ok
}

// Level returns the detail level that the parts match, and custom when they do not match any level.
func Level(parts Parts) string {
	for _, level := range Details {
		if presets[level] == parts {
			return level
		}
	}
	return DetailCustom
}

// A busy indicator is the current style's braille wheel, the moon's phases, or plain strokes.
const (
	IndicatorUnicode = "unicode"
	IndicatorEmoji   = "emoji"
	IndicatorASCII   = "ascii"
)

// Indicators has the busy indicators in the order they are offered.
var Indicators = []string{IndicatorUnicode, IndicatorEmoji, IndicatorASCII}

// How much of the mouse a client follows: every move, only clicks, drags and the wheel, or nothing.
const (
	// Every move: hover, clicks, drags and the wheel
	MouseAll = "all"
	// Clicks, drags and the wheel, no hover
	MouseClicks = "clicks"
	// Nothing: the terminal keeps the mouse, its selection and its taps to itself
	MouseOff = "off"
)

// Which events send a desktop notification: none, only the agent waiting for the user, or also the end of a reply.
const (
	NotifyOff     = "off"
	NotifyWaiting = "waiting"
	NotifyAll     = "all"
)
