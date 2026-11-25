//go:build windows

package tty

import (
	"io"
	"os"

	tea "charm.land/bubbletea/v2"
)

// The input Bubble Tea reads as it is, and false: on Windows it reads the records of the console rather than bytes, so Bubble Tea's own
// reading of the answers of a color is what the program takes
func tapped(in *os.File, _ func(tea.Msg)) (io.Reader, bool) {
	return in, false
}
