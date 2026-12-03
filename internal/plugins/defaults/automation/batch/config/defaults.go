package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Registers the settings of batches, the distributions a batch may sample from listed by distributions as the profile has them
func Register(cfg *config.Config, distributions func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Batches",
		About: "Runs of the agent over a dataset of prompts",
		Group: config.GroupSessions,
		Order: 40,
		Settings: []config.Setting{
			{Key: Size, Title: "Batch size", About: "How many rows of the dataset one worker runs in turn.", Default: 10, Counts: "rows",
				Least: config.Num(1)},
			{Key: Workers, Title: "Workers", About: "How many batches of rows run at the same time.",
				Help: "Each row also waits for a place among the runs the profile has at once.", Default: 4, Counts: "batches",
				Least: config.Num(1)},
			{Key: Distribution, Title: "Distribution", About: "Which toolsets each row is given, sampled anew for every row.",
				Default: DefaultDistribution, OptionsOf: distributions},
			{Key: Turns, Title: "Model calls", About: "The most model calls one row may make.", Default: 10, Counts: "calls",
				Least: config.Num(1)},
			{Key: Speed, Title: "Speed", About: "How fast the provider serves the rows of a batch that names no speed, and at what price.",
				Help:    "Slow asks for the cheaper tier a provider keeps for work that can wait. A model without the tier runs at normal speed.",
				Default: provider.SpeedNormal, Options: provider.SpeedOptions(provider.NormalSpeed)},
			{Key: Limit, Title: "Row time limit", About: "The longest one row may take before it is stopped and counted as failed.",
				Default: time.Duration(0), Unit: time.Minute, Empty: true},
			{Key: Retries, Title: "Retries", About: "How often a row that failed is tried again before the batch goes on.",
				Help: "Rows that still fail are tried again when you continue the batch.", Default: 0, Counts: "retries", Least: config.Num(0)},
			{Key: Reasoning, Title: "Reasoning required", About: "Discard a row none of whose replies holds reasoning.",
				Help:    "Datasets that teach reasoning want it in every sample, so a row without any is kept out of the trajectories.",
				Default: true},
			{Key: Compress, Title: "Compress after", About: "Shrink the trajectories of a batch to the token budget once it ends.",
				Help: "The budget and the helper model are those of Trajectories.", Default: false},
			{Key: Folder, Title: "Folder", About: "Where batches keep their files, each in a folder named after the batch.",
				Default: "batches", Path: &config.Path{Kind: config.PathFolder, InProfile: true}, Advanced: true},
			{Key: Distributions, Title: "Own distributions", About: "Toolset distributions of your own, beside the built in ones.",
				Default: map[string]any{}, Empty: true, Advanced: true, Entry: &config.Entry{Noun: "distribution", Fields: []config.Setting{
					{Key: About, Title: "Description", About: "What the distribution is for.", Default: ""},
					{Key: Chances, Title: "Toolsets", About: "Each toolset or tool as name:percent, separated by commas.",
						Default: "", Need: true},
				}}},
			{Key: Lines, Title: "Log lines", About: "How many lines of the log the page of a batch shows.", Default: 200, Counts: "lines",
				Least: config.Num(10), Advanced: true},
		},
	}})
}
