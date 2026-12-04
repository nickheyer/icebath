// Package pet reads and draws petdex pets: small animated companions kept as a folder holding a pet.json and a sheet of frames, one row
// of cells for each state a pet is shown in, as petdex.dev publishes them and as /hatch makes them
package pet

import (
	"math"
	"slices"
	"time"
)

// Pixels of one cell of a sheet
const (
	FrameW = 192
	FrameH = 208
)

// Time one frame of an animation is shown before the next
const Frame = 160 * time.Millisecond

// How big a pet is drawn, as a share of the pixels of its sheet: the least, the most and the size it has unless a user sets another
const (
	MinScale     = 0.1
	MaxScale     = 3.0
	DefaultScale = 0.33
)

// Columns a pet drawn in text blocks takes at least, and those its full size takes: one for every eight pixels of a cell
const (
	MinCols  = 16
	fullCols = FrameW / 8
)

// What a pet is shown doing
type State string

const (
	Idle    State = "idle"
	Wave    State = "wave"
	Run     State = "run"
	Failed  State = "failed"
	Review  State = "review"
	Jump    State = "jump"
	Waiting State = "waiting"
	// Nothing happened for a while: the first frame of idle, held still
	Asleep State = "asleep"
	// The head turned toward something, one frame for each way it looks, the frame facing front last: what a pet of the second layout of
	// petdex does at rest while something is worth a look
	Look State = "look"
)

// Ways a pet of the second layout looks: 0 up, then on clockwise in steps of 22.5 degrees (4 right, 8 down, 12 left), the frames of rows 9
// and 10 of its sheet in that order. The way its head turns back to, down toward the user, before it faces front. And the frame of Look
// that faces front, the neutral frame in row 0, column 6 of the sheet, which a sheet may leave blank
const (
	Directions = 16
	Rest       = 8
	Front      = Directions
)

// Direction of a vector of the screen in pixels, x to the right and y down, among the ways a pet looks
func Direction(dx, dy float64) int {
	step := 2 * math.Pi / Directions
	d := int(math.Round(math.Atan2(dx, -dy) / step))
	return (d%Directions + Directions) % Directions
}

// Direction a step from one toward another, the shorter way round, the same once there
func Turn(from, to int) int {
	switch diff := ((to-from)%Directions + Directions) % Directions; {
	case diff == 0:
		return from
	case diff <= Directions/2:
		return (from + 1) % Directions
	}
	return (from + Directions - 1) % Directions
}

// Every state a pet is shown in, in the order a preview goes through them
var States = []State{Idle, Wave, Run, Failed, Review, Jump, Waiting, Asleep}

// Rows of a sheet of nine rows, the first layout of petdex. The two rows a sheet of eleven adds, its second layout (spriteVersionNumber 2),
// which hold the sixteen ways the pet looks, Directions in their order, with the neutral frame facing front in row 0, column 6; and the
// rows of a sheet of eight, the layout of older pets
var (
	Rows      = []string{"idle", "running-right", "running-left", "waving", "jumping", "failed", "waiting", "running", "review"}
	LookRows  = []string{"look-1-8", "look-9-16"}
	EightRows = []string{"idle", "wave", "run", "failed", "review", "jump", "extra1", "extra2"}
)

// Rows of a sheet of the second layout of petdex: the nine, then the two of the ways the pet looks
var lookingRows = append(slices.Clone(Rows), LookRows...)

// Other names of the rows of a state, in the order they are looked for
var aliases = map[State][]string{Wave: {"wave", "waving"}, Jump: {"jump", "jumping"}, Run: {"run", "running"}, Asleep: {"idle"}}

// Layout of a sheet of so many rows: the eleven of the second layout of petdex for eleven or more, its nine for nine or ten, the older
// eight otherwise
func Layout(rows int) []string {
	switch {
	case rows >= len(lookingRows):
		return lookingRows
	case rows >= len(Rows):
		return Rows
	}
	return EightRows
}

// Row of a sheet of so many rows that holds the state, the idle row when the sheet has none for it
func Row(state State, rows int) int {
	layout := Layout(rows)
	names := aliases[state]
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

// The size kept between the least and the most, the default for no size at all
func Clamp(scale float64) float64 {
	if scale == 0 || math.IsNaN(scale) {
		return DefaultScale
	}
	return max(MinScale, min(MaxScale, scale))
}

// Columns a pet drawn in text blocks takes: those set when any are, otherwise those the size gives, never fewer than the least
func Cols(scale float64, set int) int {
	if set > 0 {
		return set
	}
	return max(MinCols, int(math.RoundToEven(fullCols*Clamp(scale))))
}
