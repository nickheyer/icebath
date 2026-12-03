package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: transportconfig.Key,
		Title:  "OpenAI responses API",
		About:  "Requests to providers that use the OpenAI Responses API",
		Order:  10,
		Settings: []config.Setting{
			{Key: TextVerbosity, Title: "Answer length", About: "How long the model's answers are.", Help: "Empty leaves it to the model.",
				Default: "", Empty: true,
				Options: config.Options(config.Option{Value: "low", Title: "Short"}, config.Option{Value: "medium", Title: "Medium"},
					config.Option{Value: "high", Title: "Long"})},
			{Key: FirstEventTimeout, Title: "First output wait", About: "How long a stream may wait for its first output before it is sent again.",
				Default: 2 * time.Minute, Empty: true, Min: config.Bound(time.Second), Env: []string{FirstEventTimeoutEnv}, Advanced: true},
			{Key: FirstEventLargeAbove, Title: "Large request size", About: "The request size from which the first output wait grows to the silence limit.",
				Default: 10000, Empty: true, Least: config.Num(1), Counts: "tokens", Env: []string{FirstEventLargeAboveEnv}, Advanced: true},
			{Key: FirstEventStrict, Title: "Fixed first output wait", About: "Keep the first output wait as it is for large requests.", Default: false,
				Env: []string{FirstEventStrictEnv}, Advanced: true},
			{Key: FirstEventMax, Title: "First output wait cap", About: "How far the first output wait may grow.", Default: time.Duration(0),
				Empty: true, Min: config.Bound(time.Second), Env: []string{FirstEventMaxEnv}, Advanced: true},
			{Key: EventTimeout, Title: "Silence limit", About: "How long a stream may go silent after its first output before it is dropped.",
				Help: "Empty works one out from the request, and 0 turns the limit off.", Default: time.Duration(0), Nullable: true, Min: config.Bound(0),
				Env: []string{EventTimeoutEnv}, Advanced: true},
			{Key: HardTimeout, Title: "Silence limit cap", About: "How far a large request's silence limit may grow.",
				Default: 1500 * time.Second, Empty: true, Min: config.Bound(time.Second), Env: []string{HardTimeoutEnv}, Advanced: true},
		},
	}})
}
