package config

import "github.com/lotekrelay/icebath/v2/internal/config"

const (
	Key = "power"
	// Background task kinds paused while running on battery.
	Waits = Key + ".waits"
	// Battery charge fraction above which paused tasks run on battery (disabled when 0).
	Above = Key + ".above"
	// Whether to pause background tasks when power-saving mode is active, even on AC power.
	Saver = Key + ".saver"
)

// Background task kinds that can be paused while on battery.
const (
	// Automatic background fetches: programs, model files, and update checks.
	Downloads = "downloads"
	// Search index builds, backfills, and database maintenance.
	Indexing = "indexing"
	// Autonomous agent background activity that invokes models, such as curator runs.
	Upkeep = "upkeep"
)

// Kinds lists the configurable background task categories in display order.
var Kinds = []config.Option{
	{Value: Downloads, Title: "Downloads", About: "Automatic program, model and update downloads"},
	{Value: Indexing, Title: "Indexing", About: "Search indexing and database cleanup"},
	{Value: Upkeep, Title: "Upkeep", About: "Automatic agent activity"},
}
