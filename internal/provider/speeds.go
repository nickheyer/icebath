package provider

import (
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Speed tier identifiers used across settings, UI pages, and messages.
const (
	SpeedNormal    = "normal"
	SpeedFast      = "fast"
	SpeedUltrafast = "ultrafast"
	// Automatic fast tier after user messages or on a session's first reply.
	SpeedAuto = "auto"
	SpeedCold = "cold"
	SpeedSlow = "slow"
)

const (
	// FastLength is the default duration of the fast-tier window for auto and cold speed modes.
	FastLength = time.Minute
	// FastAgain is the cooldown duration recorded in Facts.Refused after fast-tier capacity exhaustion.
	FastAgain = time.Hour
)

// NormalSpeed is the standard speed option.
var NormalSpeed = config.Option{Value: SpeedNormal, Title: "Normal", About: "Standard speed and pricing"}

// requestSpeeds lists per-request speed options for background work.
var requestSpeeds = []config.Option{
	{Value: SpeedSlow, Title: "Slow", About: "Slower and cheaper, for background work"},
	{Value: SpeedFast, Title: "Fast", About: "Priority processing or fast mode where supported"},
	{Value: SpeedUltrafast, Title: "Ultrafast", About: "Fastest available tier where supported"},
}

// SpeedChoices returns all session speed options, starting with Normal.
func SpeedChoices() []config.Option {
	return []config.Option{NormalSpeed, requestSpeeds[1], requestSpeeds[2],
		{Value: SpeedAuto, Title: "Automatic", About: "Use fast mode briefly after each message"},
		{Value: SpeedCold, Title: "First reply only", About: "Use fast mode on a session's first reply"},
		requestSpeeds[0]}
}

// SpeedOptions returns background-job speed options prefixed with first.
func SpeedOptions(first ...config.Option) func() []config.Option {
	return config.Options(slices.Concat(first, requestSpeeds)...)
}

// SpeedTitle returns the display label for speed, defaulting to NormalSpeed.Title.
func SpeedTitle(speed string) string {
	for _, choice := range SpeedChoices() {
		if choice.Value == speed {
			return choice.Title
		}
	}
	return NormalSpeed.Title
}
