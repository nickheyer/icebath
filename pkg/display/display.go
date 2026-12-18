// Package display defines string constants and presets for UI display, density, progress, fold, indicator, mouse, and notification settings.
package display

import "sync"

// Status bar placement options.
const (
	StatusTop    = "top"
	StatusBottom = "bottom"
	StatusOff    = "off"
)

// Transcript line spacing options.
const (
	DensityComfortable = "comfortable"
	DensityCompact     = "compact"
	DensityDense       = "dense"
)

// Densities lists transcript density values from roomiest to tightest.
var Densities = []string{DensityComfortable, DensityCompact, DensityDense}

// Tool call progress display modes.
const (
	ProgressOff     = "off"
	ProgressNew     = "new"
	ProgressAll     = "all"
	ProgressVerbose = "verbose"
)

// Progresses lists tool progress values from least to most verbose.
var Progresses = []string{ProgressOff, ProgressNew, ProgressAll, ProgressVerbose}

// Transcript detail presets; DetailCustom applies when individual parts are modified.
const (
	DetailMinimal    = "minimal"
	DetailNormal     = "normal"
	DetailDetailed   = "detailed"
	DetailEverything = "everything"
	DetailCustom     = "custom"
)

// Details lists selectable detail presets from least to most verbose.
var Details = []string{DetailMinimal, DetailNormal, DetailDetailed, DetailEverything}

// Visibility states for reasoning and collapsible transcript sections.
const (
	FoldHidden = "hidden"
	FoldFolded = "folded"
	FoldOpen   = "open"
	// FoldDetail defers visibility to the active detail preset.
	FoldDetail = "detail"
)

// Parts stores the concrete settings expanded from a detail preset.
type Parts struct {
	Progress, Reasoning string
	Open                bool
}

// presets maps each named detail level to its Parts, built on first use.
var presets = sync.OnceValue(func() map[string]Parts {
	return map[string]Parts{
		DetailMinimal:    {Progress: ProgressOff, Reasoning: FoldHidden},
		DetailNormal:     {Progress: ProgressAll, Reasoning: FoldFolded},
		DetailDetailed:   {Progress: ProgressAll, Reasoning: FoldOpen, Open: true},
		DetailEverything: {Progress: ProgressVerbose, Reasoning: FoldOpen, Open: true},
	}
})

// Preset returns the Parts for level, or false if level is custom or unknown.
func Preset(level string) (Parts, bool) {
	parts, ok := presets()[level]
	return parts, ok
}

// Level returns the detail preset matching parts, or DetailCustom if none matches.
func Level(parts Parts) string {
	known := presets()
	for _, level := range Details {
		if known[level] == parts {
			return level
		}
	}
	return DetailCustom
}

// Busy spinner indicator styles.
const (
	IndicatorUnicode = "unicode"
	IndicatorEmoji   = "emoji"
	IndicatorASCII   = "ascii"
)

// Indicators lists busy indicator styles in display order.
var Indicators = []string{IndicatorUnicode, IndicatorEmoji, IndicatorASCII}

// Mouse event tracking modes.
const (
	// Track hover, clicks, drags, and scroll wheel.
	MouseAll = "all"
	// Track clicks, drags, and scroll wheel without hover.
	MouseClicks = "clicks"
	// Disable mouse tracking so the terminal handles selection natively.
	MouseOff = "off"
)

// Desktop notification trigger modes.
const (
	NotifyOff     = "off"
	NotifyWaiting = "waiting"
	NotifyAll     = "all"
)
