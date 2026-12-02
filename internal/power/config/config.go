package config

import "github.com/nickheyer/icebath/v2/internal/config"

const (
	Key = "power"
	// Kinds of background work that wait while the computer runs on battery
	Waits = Key + ".waits"
	// Charge, as a share, above which waiting work runs on battery anyway, never when zero
	Above = Key + ".above"
	// Waiting work waits too while the system saves power, plugged in or not
	Saver = Key + ".saver"
)

// Kinds of background work the settings may hold for the wall
const (
	// Files fetched with nobody asking: programs, files of models, a look for a new version
	Downloads = "downloads"
	// Search indexes built or filled, databases tidied
	Indexing = "indexing"
	// Work an agent does on its own, which calls models, such as the curator's runs
	Upkeep = "upkeep"
)

// Every kind, in the order they are listed, each with what a person calls it
var Kinds = []config.Option{
	{Value: Downloads, Title: "Downloads", About: "Programs, model files and new versions fetched on their own"},
	{Value: Indexing, Title: "Indexing", About: "Search indexes built and databases tidied"},
	{Value: Upkeep, Title: "Upkeep", About: "What agents do on their own, such as the curator's runs"},
}
