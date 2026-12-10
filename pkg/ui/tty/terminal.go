package tty

import (
	"errors"
	"os"
	"strconv"

	"github.com/charmbracelet/x/term"
)

// ttyState stores saved terminal states and stty/console restore strings.
type ttyState struct {
	in, out           *os.File
	inState, outState *term.State
	orig              string
}

// restore reverts input and output descriptors to their saved states.
func (t *ttyState) restore() error {
	var err error
	if t.inState != nil {
		err = term.Restore(t.in.Fd(), t.inState)
	}
	if t.outState != nil {
		err = errors.Join(err, term.Restore(t.out.Fd(), t.outState))
	}
	return err
}

// envSize parses a positive integer from environment variable name, or returns def.
func envSize(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n > 0 {
		return n
	}
	return def
}
