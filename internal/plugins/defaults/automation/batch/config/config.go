package config

// Settings each profile has for the batches it runs
const (
	Key = "batch"
	// Folder the batches keep their files in, one folder of each batch's name below it; the profile's batches folder when empty
	Folder = Key + ".folder"
	// Rows of one batch of the dataset, which one worker runs in turn
	Size = Key + ".batch_size"
	// Batches run at the same time
	Workers = Key + ".num_workers"
	// Toolset distribution the toolsets of each row are sampled from when a batch names none
	Distribution = Key + ".distribution"
	// Distributions of the person's own beside the built in ones, by name, each a description and the chances of its toolsets
	Distributions = Key + ".distributions"
	// Most model calls of a row
	Turns = Key + ".max_turns"
	// How fast the provider serves the rows of a batch that names no speed: normal, slow, fast or ultrafast
	Speed = Key + ".speed"
	// Longest a row may take
	Limit = Key + ".row_timeout"
	// Times a row that failed is tried again before its batch goes on
	Retries = Key + ".retries"
	// A row none of whose replies holds reasoning is discarded
	Reasoning = Key + ".require_reasoning"
	// The trajectories of a batch are compressed once it ends
	Compress = Key + ".compress"
	// Lines of a batch's log its page shows
	Lines = Key + ".log_lines"
)

// Fields of one distribution of the person's own: what it is for, and its toolsets each with its chance, such as web:90, file:60
const (
	About   = "description"
	Chances = "toolsets"
)

// Distribution a batch samples from when the settings name none
const DefaultDistribution = "default"
