package msalruntime

import (
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// pkgLog returns the logger tagged with this package name.
func pkgLog() zerolog.Logger { return log.With().Str("logger", "internal/msalruntime").Logger() }
