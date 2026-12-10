//go:build windows

package tty

import (
	"io"
	"os"

	tea "charm.land/bubbletea/v2"
)

// tapped returns in unchanged on Windows, where Bubble Tea handles console color replies
// and console close events terminate the process directly.
func tapped(in *os.File, _ func(tea.Msg), _ func(error)) (io.Reader, bool) {
	return in, false
}
