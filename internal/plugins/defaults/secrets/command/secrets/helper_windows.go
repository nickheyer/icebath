//go:build windows

package secrets

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"
)

// helper is unsupported on Windows because the command runs through POSIX sh -c.
func helper(context.Context, string, time.Duration, map[string]string) (string, bool) {
	log.Warn().Msg("Command secret store requires /bin/sh, which is unavailable on Windows; no variables were set")
	return "", false
}
