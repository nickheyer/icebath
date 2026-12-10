//go:build !windows

package tty

import (
	"io"
	"os"

	tea "charm.land/bubbletea/v2"
)

// tappedInput wraps the terminal *os.File to emit complete OSC 10/11 replies while passing bytes through unchanged.
type tappedInput struct {
	*os.File
	scan colorScan
	// ended is called when a read fails or hits EOF.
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

// tapped wraps in to detect OSC 10/11 color replies and report read errors or EOF.
func tapped(in *os.File, send func(tea.Msg), ended func(error)) (io.Reader, bool) {
	return &tappedInput{File: in, scan: colorScan{send: send}, ended: ended}, true
}
