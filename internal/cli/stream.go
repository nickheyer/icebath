package cli

import (
	"errors"
	"io"
)

// Each reads a server stream to its end for a command and passes every event to take. A service closes a stream after its last event, so
// the end of the stream returns nil. A failed read returns its error, and an error from take stops the reading and is returned.
func Each[T any](receive func() (T, error), take func(event T) error) error {
	for {
		event, err := receive()
		switch {
		case errors.Is(err, io.EOF):
			return nil
		case err != nil:
			return err
		}
		if err := take(event); err != nil {
			return err
		}
	}
}
