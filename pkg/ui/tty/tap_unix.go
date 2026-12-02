//go:build !windows

package tty

import (
	"io"
	"os"

	tea "charm.land/bubbletea/v2"
)

// The terminal's input as Bubble Tea reads it, its bytes going on unchanged while the answers of a color among them go to the program
// whole; still the file it is, so Bubble Tea waits on it and cancels its reading as it does on the file itself
type tappedInput struct {
	*os.File
	scan colorScan
}

func (t *tappedInput) Read(b []byte) (int, error) {
	n, err := t.File.Read(b)
	if n > 0 {
		t.scan.scan(b[:n])
	}
	return n, err
}

// The input Bubble Tea reads, with the answers of a color handed to the program as they pass, and true: the program takes those in place
// of Bubble Tea's own
func tapped(in *os.File, send func(tea.Msg)) (io.Reader, bool) {
	return &tappedInput{File: in, scan: colorScan{send: send}}, true
}
