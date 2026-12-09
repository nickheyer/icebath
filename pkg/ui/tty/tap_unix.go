//go:build !windows

package tty

import (
	"io"
	"os"

	tea "charm.land/bubbletea/v2"
)

// tappedInput is the terminal input that Bubble Tea reads. Its bytes pass through unchanged, and each full color answer among them also
// goes to the program. It embeds the file, so Bubble Tea waits on it and cancels reads the same way it does for the plain file
type tappedInput struct {
	*os.File
	scan colorScan
	// ended learns that a read failed or hit the input end, which happens when the terminal vanishes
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

// tapped wraps in for Bubble Tea to read, and sends each color answer in it to the program while the bytes pass.
// A true result means the program reads those answers instead of Bubble Tea.
// ended learns that a read failed or hit the input end.
func tapped(in *os.File, send func(tea.Msg), ended func(error)) (io.Reader, bool) {
	return &tappedInput{File: in, scan: colorScan{send: send}, ended: ended}, true
}
