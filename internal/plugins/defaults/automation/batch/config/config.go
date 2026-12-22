package config

// Batch configuration keys for each profile.
const (
	Key = "batch"
	// Parent folder for batch runs (defaults to the profile's batches folder).
	Folder = Key + ".folder"
	// Number of dataset rows processed sequentially by each worker.
	Size = Key + ".batch_size"
	// Number of batches processed concurrently.
	Workers = Key + ".num_workers"
	// Default toolset distribution used when a batch does not specify one.
	Distribution = Key + ".distribution"
	// Custom toolset distributions defined by the user, keyed by name with description and toolset probabilities.
	Distributions = Key + ".distributions"
	// Maximum model calls allowed per row.
	Turns = Key + ".max_turns"
	// Default provider processing speed (normal, slow, fast, or ultrafast).
	Speed = Key + ".speed"
	// Maximum duration allowed per row.
	Limit = Key + ".row_timeout"
	// Maximum retry attempts for a failed row.
	Retries = Key + ".retries"
	// Discard rows with replies that contain no reasoning.
	Reasoning = Key + ".require_reasoning"
	// Compress batch trajectories after the run finishes.
	Compress = Key + ".compress"
	// Number of trailing log lines returned with a batch.
	Lines = Key + ".log_lines"
)

// Custom distribution field keys (for example: web:90, file:60).
const (
	About   = "description"
	Chances = "toolsets"
)

// DefaultDistribution is the distribution name used when none is configured.
const DefaultDistribution = "default"
