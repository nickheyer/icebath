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
	// ended learns that a read failed or hit the input's end, as a vanished terminal causes.
	ended func(error)
}

func (t *tappedInput) Read(b []byte) (int, error) {
	n, err := t.File.Read(b)
	if n > 0 {
		t.scan.scan(b[:n])
	}
	if err != nil && t.ended != nil {
		t.ended(err)
	}
	return n, err
}

// tapped returns the input Bubble Tea reads, with color answers handed to the program as they pass.
// True says the program takes those answers instead of Bubble Tea.
// Ended learns that a read failed or hit the input's end.
func tapped(in *os.File, send func(tea.Msg), ended func(error)) (io.Reader, bool) {
	return &tappedInput{File: in, scan: colorScan{send: send}, ended: ended}, true
}
