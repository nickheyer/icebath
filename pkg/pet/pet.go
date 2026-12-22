// Package pet loads petdex sprite sheets and manifests and says how a sheet is laid out.
package pet

import (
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

// Frame is how long each animation frame of a sheet plays.
const Frame = 160 * time.Millisecond

// State names an animation a sheet holds.
type State string

const (
	Idle    State = "idle"
	Wave    State = "wave"
	Run     State = "run"
	Failed  State = "failed"
	Review  State = "review"
	Jump    State = "jump"
	Waiting State = "waiting"
	// Static first frame of idle.
	Asleep State = "asleep"
	// Directional look-around frames (v2 layout), ending with the front-facing neutral frame.
	Look State = "look"
)

// Directional look layout: 16 poses on rows 9 and 10, direction 0 facing up and each next one turning 22.5 degrees clockwise, and
// Front, the index after them of the optional neutral pose at row 0, column 6.
const (
	Directions = 16
	Front      = Directions
)

// States lists the animation states a sheet's rows hold, in display order.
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
