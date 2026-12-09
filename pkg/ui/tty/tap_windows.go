//go:build windows

package tty

import (
	"io"
	"os"

	tea "charm.land/bubbletea/v2"
)

// tapped returns the input unchanged, and false.
// On Windows, Bubble Tea reads console records and takes the color answers itself.
// A closing console ends the process with its close event, so ended is never called.
func tapped(in *os.File, _ func(tea.Msg), _ func(error)) (io.Reader, bool) {
	return in, false
}
