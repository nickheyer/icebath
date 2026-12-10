package config

// Profile settings for saving session trajectories.
const (
	Key = "trajectories"
	// Save enables saving each session trajectory after a reply finishes.
	Save = Key + ".save"
	// Folder sets the trajectory storage directory (defaults to the profile trajectories folder).
	Folder = Key + ".folder"
)

// Profile settings for the trajectory compressor.
const (
	CompressKey = Key + ".compress"
	// Tokenizer specifies a Hugging Face repository or local tokenizer directory.
	Tokenizer = CompressKey + ".tokenizer"
	// Target and Summary set the target maximum tokens and summary token budget.
	Target  = CompressKey + ".target_max_tokens"
	Summary = CompressKey + ".summary_target_tokens"
	// Turn preservation flags and trailing turn count.
	FirstSystem = CompressKey + ".protect_first_system"
	FirstHuman  = CompressKey + ".protect_first_human"
	FirstGPT    = CompressKey + ".protect_first_gpt"
	FirstTool   = CompressKey + ".protect_first_tool"
	Last        = CompressKey + ".protect_last_n_turns"
	// Sampling temperature, retry limit, and initial retry delay.
	Temperature = CompressKey + ".temperature"
	Retries     = CompressKey + ".max_retries"
	Delay       = CompressKey + ".retry_delay"
	// Controls appending a summary notice to the system turn.
	Notice     = CompressKey + ".add_summary_notice"
	NoticeText = CompressKey + ".summary_notice_text"
	// Output filename/directory suffix for compressed results.
	Suffix = CompressKey + ".output_suffix"
	// Request concurrency limit and per-trajectory timeout.
	Concurrency = CompressKey + ".max_concurrent_requests"
	Timeout     = CompressKey + ".per_trajectory_timeout"
	// Metrics output toggles and summary metrics filename.
	Metrics       = CompressKey + ".metrics_enabled"
	PerTrajectory = CompressKey + ".metrics_per_trajectory"
	MetricsFile   = CompressKey + ".metrics_output_file"
)

// Task is the auxiliary task name for trajectory summarization.
const Task = "trajectory_summary"

// DefaultNotice is appended to the system message when summary notices are enabled.
const DefaultNotice = "\n\nSome of your previous tool responses may be summarized to preserve context."
