package msalruntime

import (
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// Logger named after this package, every record of the package carries it
func pkgLog() zerolog.Logger { return log.With().Str("logger", "internal/msalruntime").Logger() }
