package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Register adds the batch settings section and its available distribution options.
func Register(cfg *config.Config, distributions func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Batches",
		About: "Run the agent on prompt datasets",
		Group: config.GroupSessions,
		Order: 40,
		Settings: []config.Setting{
			{Key: Size, Title: "Batch size", About: "How many rows each worker processes in sequence.", Default: 10, Counts: "rows",
				Least: config.Num(1)},
			{Key: Workers, Title: "Workers", About: "Batches processed concurrently.",
				Help: "Each row also counts toward the profile's concurrent run limit.", Default: 4, Counts: "batches",
				Least: config.Num(1)},
			{Key: Distribution, Title: "Distribution", About: "Distribution used to sample toolsets for each row.",
				Default: DefaultDistribution, OptionsOf: distributions},
			{Key: Turns, Title: "Model calls", About: "Maximum model calls per row.", Default: 10, Counts: "calls",
				Least: config.Num(1)},
			{Key: Speed, Title: "Speed", About: "Default processing tier for batch runs.",
				Help:    "Slow uses a cheaper tier when supported, or normal speed otherwise.",
				Default: provider.SpeedNormal, Options: provider.SpeedOptions(provider.NormalSpeed)},
			{Key: Limit, Title: "Row time limit", About: "Maximum duration before a row fails.",
				Default: time.Duration(0), Unit: time.Minute, Empty: true},
			{Key: Retries, Title: "Retries", About: "Retry limit per failed row.",
				Help: "Resuming the batch retries any rows that still show as failed.", Default: 0, Counts: "retries", Least: config.Num(0)},
			{Key: Reasoning, Title: "Reasoning required", About: "Exclude rows without reasoning in their replies.",
				Help:    "Excludes samples without reasoning from exported training data.",
				Default: true},
			{Key: Compress, Title: "Compress on completion", About: "Compress completed batch trajectories to the token budget.",
				Help: "Use the budget and helper model configured in Trajectories.", Default: false},
			{Key: Folder, Title: "Folder", About: "Folder for batch files, with one subfolder per batch.",
				Default: "batches", Path: &config.Path{Kind: config.PathFolder, InProfile: true}, Advanced: true},
			{Key: Distributions, Title: "Custom distributions", About: "Custom toolset distributions alongside the built-in options.",
				Default: map[string]any{}, Empty: true, Advanced: true, Entry: &config.Entry{Noun: "distribution", Fields: []config.Setting{
					{Key: About, Title: "Description", About: "What the distribution is for, listed with it.", Default: ""},
					{Key: Chances, Title: "Toolsets", About: "Each toolset or tool as name:percent, separated by commas.",
						Default: "", Need: true},
				}}},
			{Key: Lines, Title: "Log lines", About: "Trailing log lines returned when a batch is read.", Default: 200, Counts: "lines",
				Least: config.Num(10), Advanced: true},
		},
	}})
}
