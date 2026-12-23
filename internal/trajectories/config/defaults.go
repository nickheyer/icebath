package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Trajectories",
		About: "Save session traces for training",
		Group: config.GroupSessions,
		Order: 42,
		Settings: []config.Setting{
			{Key: Save, Title: "Enabled", About: "Save a session trajectory after each agent reply.",
				Help: "Completed replies go to trajectory_samples.jsonl, and other outcomes go to failed_trajectories.jsonl. Secrets are masked.", Default: false},
			{Key: Folder, Title: "Folder", About: "Folder for saved trajectories.", Default: "trajectories",
				Path: &config.Path{Kind: config.PathFolder, InProfile: true}, Advanced: true},
		},
	}, {
		Key:    CompressKey,
		Parent: Key,
		Title:  "Compressor",
		About:  "Compress trajectories to a token budget for training",
		Settings: []config.Setting{
			{Key: Target, Title: "Token budget", About: "Maximum tokens per compressed trajectory.", Default: 15250,
				Counts: "tokens", Least: config.Num(1)},
			{Key: Summary, Title: "Summary size", About: "Target token count for the summary replacing the middle of a trajectory.", Default: 750,
				Counts: "tokens", Least: config.Num(1)},
			{Key: Tokenizer, Title: "Tokenizer", About: "Tokenizer to use for token counts.",
				Help: "Enter the Hugging Face repository or local tokenizer folder for the model you train.", Default: "", Empty: true},
			{Key: Last, Title: "Recent messages", About: "Recent messages to preserve in full.", Default: 4, Counts: "messages",
				Least: config.Num(0)},
			{Key: FirstSystem, Title: "Keep first system", About: "Preserve the first system message in full.", Default: true,
				Advanced: true},
			{Key: FirstHuman, Title: "Keep first user message", About: "Preserve the first user message in full.", Default: true, Advanced: true},
			{Key: FirstGPT, Title: "Keep first reply", About: "Preserve the first agent reply in full.", Default: true, Advanced: true},
			{Key: FirstTool, Title: "Keep first result", About: "Preserve the first tool result in full.", Default: true, Advanced: true},
			{Key: Concurrency, Title: "Concurrency", About: "Maximum simultaneous summary requests.", Default: 50,
				Counts: "summaries", Least: config.Num(1)},
			{Key: Timeout, Title: "Timeout", About: "Maximum processing time per trajectory before it is skipped.",
				Default: 300 * time.Second, Min: config.Bound(time.Second)},
			{Key: Temperature, Title: "Temperature", About: "Sampling temperature for summaries.", Default: 0.3,
				Counts: config.Plain, Least: config.Num(0), Most: config.Num(2), Advanced: true},
			{Key: Retries, Title: "Attempts", About: "Maximum summary attempts before using a fallback.",
				Default: 3, Counts: "attempts", Least: config.Num(1), Advanced: true},
			{Key: Delay, Title: "Retry delay", About: "Initial delay before retrying a summary.", Default: 2 * time.Second,
				Help: "The delay increases with each retry, with random variation, up to 30 seconds.", Min: config.Bound(0), Advanced: true},
			{Key: Notice, Title: "Summary notice", About: "Add a system notice that tool results may be summarized.",
				Default: true, Advanced: true},
			{Key: NoticeText, Title: "Notice text", About: "System message notice appended to compressed trajectories.",
				Default: DefaultNotice, Advanced: true},
			{Key: Suffix, Title: "Filename suffix", About: "Suffix for compressed files and folders.", Default: "_compressed",
				Advanced: true},
			{Key: Metrics, Title: "Metrics", About: "Save compression metrics alongside the output.", Default: true},
			{Key: PerTrajectory, Title: "Inline metrics", About: "Include metrics in each compressed trajectory.", Default: true,
				Advanced: true},
			{Key: MetricsFile, Title: "Metrics file", About: "Metrics filename for compressed folders.",
				Default: "compression_metrics.json", Advanced: true},
		},
	}})
}
