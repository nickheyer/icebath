//go:build windows

package secrets

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"
)

// The helper is a POSIX sh -c command line, so Windows runs none
func helper(context.Context, string, time.Duration, map[string]string) (string, bool) {
	log.Warn().Msg("The command secret store needs /bin/sh, which Windows lacks, so it gives no value here")
	return "", false
}
