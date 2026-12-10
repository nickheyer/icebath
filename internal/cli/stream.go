package cli

import (
	"errors"
	"io"
)

// Each reads events from receive until io.EOF and passes each to take, returning the first non-EOF error.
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
