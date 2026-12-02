package config

// Settings each profile has for the trajectories of its sessions
const (
	Key = "trajectories"
	// The trajectory of every turn's session is saved as its turn ends
	Save = Key + ".save"
	// Folder the trajectories of the turns are saved in; the profile's trajectories folder when empty
	Folder = Key + ".folder"
)

// Settings of the compressor of trajectories, which shrinks them to a token budget for training
const (
	CompressKey = Key + ".compress"
	// Tokenizer the tokens of each turn are counted with: a Hugging Face repository or a folder of its files
	Tokenizer = CompressKey + ".tokenizer"
	// Tokens a trajectory may hold at most, and those the summary that takes the place of its middle aims at
	Target  = CompressKey + ".target_max_tokens"
	Summary = CompressKey + ".summary_target_tokens"
	// The first turn of each speaker kept whole, and the last turns
	FirstSystem = CompressKey + ".protect_first_system"
	FirstHuman  = CompressKey + ".protect_first_human"
	FirstGPT    = CompressKey + ".protect_first_gpt"
	FirstTool   = CompressKey + ".protect_first_tool"
	Last        = CompressKey + ".protect_last_n_turns"
	// Sampling temperature of the summaries, the attempts at one and the wait before the second
	Temperature = CompressKey + ".temperature"
	Retries     = CompressKey + ".max_retries"
	Delay       = CompressKey + ".retry_delay"
	// The system turn says some results may be summarized, in these words
	Notice     = CompressKey + ".add_summary_notice"
	NoticeText = CompressKey + ".summary_notice_text"
	// Ending a compressed file or folder takes after its name
	Suffix = CompressKey + ".output_suffix"
	// Summaries asked at once, and the longest one trajectory may take
	Concurrency = CompressKey + ".max_concurrent_requests"
	Timeout     = CompressKey + ".per_trajectory_timeout"
	// The metrics are written, each compressed trajectory carries its own, and the file they go to
	Metrics       = CompressKey + ".metrics_enabled"
	PerTrajectory = CompressKey + ".metrics_per_trajectory"
	MetricsFile   = CompressKey + ".metrics_output_file"
)

// Helper task of the helper models that writes the summaries of the compressor
const Task = "trajectory_summary"

// What the system turn of a compressed trajectory gains when the settings name nothing
const DefaultNotice = "\n\nSome of your previous tool responses may be summarized to preserve context."
