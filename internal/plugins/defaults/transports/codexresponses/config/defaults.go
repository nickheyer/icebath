package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: transportconfig.Key,
		Title:  "OpenAI responses API",
		About:  "Requests to providers that use the OpenAI Responses API",
		Order:  10,
		Settings: []config.Setting{
			{Key: TextVerbosity, Title: "Answer length", About: "Preferred response length.", Help: "Leave blank to use the model default.",
				Default: "", Empty: true,
				Options: config.Options(config.Option{Value: "low", Title: "Short"}, config.Option{Value: "medium", Title: "Medium"},
					config.Option{Value: "high", Title: "Long"})},
			{Key: FirstEventTimeout, Title: "First response timeout", About: "Retry a stream if no output arrives within this time.",
				Default: 2 * time.Minute, Empty: true, Min: config.Bound(time.Second), Env: []string{FirstEventTimeoutEnv}, Advanced: true},
			{Key: FirstEventLargeAbove, Title: "Large request threshold", About: "Request size above which the first response timeout grows toward the idle timeout.",
				Default: 10000, Empty: true, Least: config.Num(1), Counts: "tokens", Env: []string{FirstEventLargeAboveEnv}, Advanced: true},
			{Key: FirstEventStrict, Title: "Fixed initial timeout", About: "Keep the first response timeout fixed for large requests.", Default: false,
				Env: []string{FirstEventStrictEnv}, Advanced: true},
			{Key: FirstEventMax, Title: "Initial timeout cap", About: "Maximum adjusted first response timeout.", Default: time.Duration(0),
				Empty: true, Min: config.Bound(time.Second), Env: []string{FirstEventMaxEnv}, Advanced: true},
			{Key: EventTimeout, Title: "Idle timeout", About: "Maximum inactivity after the first output before closing the stream.",
				Help: "Leave blank to calculate from the request. Set 0 to disable.", Default: time.Duration(0), Nullable: true, Min: config.Bound(0),
				Env: []string{EventTimeoutEnv}, Advanced: true},
			{Key: HardTimeout, Title: "Idle timeout cap", About: "Maximum adjusted idle timeout for large requests.",
				Default: 1500 * time.Second, Empty: true, Min: config.Bound(time.Second), Env: []string{HardTimeoutEnv}, Advanced: true},
			{Key: Compress, Title: "Compressed Codex requests", About: "Compress request bodies sent to ChatGPT's Codex service.",
				Help: "Turn off if a network filter refuses compressed uploads.", Default: true, Advanced: true},
		},
	}})
}
