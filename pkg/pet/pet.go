// Package pet loads and animates petdex sprite sheets and manifests.
package pet

import (
	"math"
	"slices"
	"sync"
	"time"
)

// Pixel dimensions of a single sprite sheet frame cell.
const (
	FrameW = 192
	FrameH = 208
)

// MaxPixels bounds the decoded size of hatched pet artwork.
const MaxPixels = 100_000_000

// Frame is the duration each animation frame is displayed.
const Frame = 160 * time.Millisecond

// Display scale bounds and default scale factor relative to native frame pixel size.
const (
	MinScale     = 0.1
	MaxScale     = 3.0
	DefaultScale = 0.33
)

// Terminal column bounds for block-rendered pets (1 column per 8 pixels at full size). MostCols caps any requested width, three
// times the widest width a size can derive.
const (
	MinCols  = 16
	MostCols = 3 * fullCols * MaxScale
	fullCols = FrameW / 8
)

// State identifies a pet animation state.
type State string

const (
	Idle    State = "idle"
	Wave    State = "wave"
	Run     State = "run"
	Failed  State = "failed"
	Review  State = "review"
	Jump    State = "jump"
	Waiting State = "waiting"
	// Static first frame of idle, shown after prolonged inactivity.
	Asleep State = "asleep"
	// Directional look-around frames (v2 layout), ending with the front-facing neutral frame.
	Look State = "look"
)

// Directional look constants: 16 clockwise angles in 22.5-degree steps starting up (rows 9-10),
// Rest (downward toward the user), and Front (optional neutral frame at row 0, column 6).
const (
	Directions = 16
	Rest       = 8
	Front      = Directions
)

// Direction quantizes a screen-space vector (dx right, dy down) into one of the 16 look indices.
func Direction(dx, dy float64) int {
	step := 2 * math.Pi / Directions
	d := int(math.Round(math.Atan2(dx, -dy) / step))
	return (d%Directions + Directions) % Directions
}

// Turn steps from one look direction toward to along the shorter arc, returning from when equal.
func Turn(from, to int) int {
	switch diff := ((to-from)%Directions + Directions) % Directions; {
	case diff == 0:
		return from
	case diff <= Directions/2:
		return (from + 1) % Directions
	}
	return (from + Directions - 1) % Directions
}

// States lists all previewable pet states in display order.
var States = []State{Idle, Wave, Run, Failed, Review, Jump, Waiting, Asleep}

// Sheet row layouts: 9-row v1 layout, 2-row v2 directional extension (spriteVersionNumber 2), and 8-row v0 layout.
var (
	Rows      = []string{"idle", "running-right", "running-left", "waving", "jumping", "failed", "waiting", "running", "review"}
	LookRows  = []string{"look-1-8", "look-9-16"}
	EightRows = []string{"idle", "wave", "run", "failed", "review", "jump", "extra1", "extra2"}
)

// lookingRows combines the 9-row v1 layout with the 2 look-around rows, built on first use.
var lookingRows = sync.OnceValue(func() []string { return append(slices.Clone(Rows), LookRows...) })

// aliases maps State values to candidate sheet row names in lookup order, built on first use.
var aliases = sync.OnceValue(func() map[State][]string {
	return map[State][]string{Wave: {"wave", "waving"}, Jump: {"jump", "jumping"}, Run: {"run", "running"}, Asleep: {"idle"}}
})

// Layout returns the row-name slice corresponding to a sheet with rows total rows.
func Layout(rows int) []string {
	switch {
	case rows >= len(lookingRows()):
		return lookingRows()
	case rows >= len(Rows):
		return Rows
	}
	return EightRows
}

// Row returns the row index for state in a sheet with rows total rows, falling back to 0 (idle).
func Row(state State, rows int) int {
	layout := Layout(rows)
	names := aliases()[state]
	if names == nil {
		names = []string{string(state)}
	}
	for _, name := range names {
		if at := slices.Index(layout, name); at >= 0 && at < max(rows, 1) {
			return at
		}
	}
	return 0
}

// Clamp constrains scale to [MinScale, MaxScale], returning DefaultScale if zero or NaN.
func Clamp(scale float64) float64 {
	if scale == 0 || math.IsNaN(scale) {
		return DefaultScale
	}
	return max(MinScale, min(MaxScale, scale))
}

// Cols returns the column width for a block-rendered pet, using set if positive (at most MostCols) or deriving from scale.
func Cols(scale float64, set int) int {
	if set > 0 {
		return min(set, MostCols)
	}
	return max(MinCols, int(math.RoundToEven(fullCols*Clamp(scale))))
}
