package provider

import (
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Words of the speeds a setting keeps: the one list every setting of speed, every page and every text of speed reads
const (
	SpeedNormal    = "normal"
	SpeedFast      = "fast"
	SpeedUltrafast = "ultrafast"
	// Fast for a while after each message a user sends, and the same on a session's first reply alone
	SpeedAuto = "auto"
	SpeedCold = "cold"
	SpeedSlow = "slow"
)

const (
	// How long the window of automatic and first reply speed stays open while no setting says
	FastLength = time.Minute
	// How long a model whose provider refused the faster tier for want of room is not asked for it again on that account: the until
	// remedy of the tier's refusal, Until(time.Now().Add(FastAgain)), kept with what the provider taught of the model
	FastAgain = time.Hour
)

// Normal speed among the choices of a Speed setting, kept as its word where a setting left empty takes the speed of something else
var NormalSpeed = config.Option{Value: SpeedNormal, Title: "Normal", About: "The provider's usual speed and price"}

// The speeds a single request asks for besides normal speed, as a setting of work nobody waits on offers them
var requestSpeeds = []config.Option{
	{Value: SpeedSlow, Title: "Slow", About: "Cheaper and slower, for work that can wait"},
	{Value: SpeedFast, Title: "Fast", About: "Priority processing, or the fast mode, where the model has it"},
	{Value: SpeedUltrafast, Title: "Ultrafast", About: "The provider's fastest tier, for the models that have it"},
}

// Every speed of a session's Speed setting, normal first
func SpeedChoices() []config.Option {
	return []config.Option{NormalSpeed, requestSpeeds[1], requestSpeeds[2],
		{Value: SpeedAuto, Title: "Automatic", About: "Fast for a while after each message you send"},
		{Value: SpeedCold, Title: "First reply only", About: "Fast for a while on a session's first reply"},
		requestSpeeds[0]}
}

// Choices of a Speed setting of work nobody waits on, such as a helper job or a subagent: those given, normal speed or what the setting
// left empty takes, then slow, fast and ultrafast
func SpeedOptions(first ...config.Option) func() []config.Option {
	return config.Options(slices.Concat(first, requestSpeeds)...)
}

// Title of a speed, the title of normal speed for a word that names none
func SpeedTitle(speed string) string {
	for _, choice := range SpeedChoices() {
		if choice.Value == speed {
			return choice.Title
		}
	}
	return NormalSpeed.Title
}
