package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Trajectories",
		About: "Sessions kept as the steps training tools read",
		Group: config.GroupSessions,
		Order: 42,
		Settings: []config.Setting{
			{Key: Save, Title: "Save each session", About: "Keep the trajectory of a session every time a reply of the agent ends.",
				Help: "Replies that ended in an answer go to trajectory_samples.jsonl and the others to failed_trajectories.jsonl, every " +
					"secret masked.", Default: false},
			{Key: Folder, Title: "Folder", About: "Where the saved trajectories go.", Default: "", Zero: "In the profile",
				Path: &config.Path{Kind: config.PathFolder}, Advanced: true},
		},
	}, {
		Key:    CompressKey,
		Parent: Key,
		Title:  "Compressor",
		About:  "Shrinks trajectories to a token budget for training",
		Settings: []config.Setting{
			{Key: Target, Title: "Token budget", About: "The most tokens a trajectory may hold once compressed.", Default: 15250,
				Counts: "tokens", Least: config.Num(1)},
			{Key: Summary, Title: "Summary size", About: "The tokens the summary that takes the place of the middle aims at.", Default: 750,
				Counts: "tokens", Least: config.Num(1)},
			{Key: Tokenizer, Title: "Tokenizer", About: "The tokenizer of the model whose tokens are counted.",
				Help:    "A Hugging Face repository, such as moonshotai/Kimi-K2-Thinking, or a folder holding the files of a tokenizer.",
				Default: "moonshotai/Kimi-K2-Thinking"},
			{Key: Last, Title: "Keep the last", About: "How many messages at the end are kept whole.", Default: 4, Counts: "messages",
				Least: config.Num(0), Zero: "None"},
			{Key: FirstSystem, Title: "Keep first system", About: "Keep the first message of the system whole.", Default: true,
				Advanced: true},
			{Key: FirstHuman, Title: "Keep first human", About: "Keep the first message of the person whole.", Default: true, Advanced: true},
			{Key: FirstGPT, Title: "Keep first reply", About: "Keep the first reply of the agent whole.", Default: true, Advanced: true},
			{Key: FirstTool, Title: "Keep first result", About: "Keep the first result of a tool whole.", Default: true, Advanced: true},
			{Key: Concurrency, Title: "Summaries at once", About: "How many summaries are asked for at the same time.", Default: 50,
				Counts: "summaries", Least: config.Num(1)},
			{Key: Timeout, Title: "Time limit", About: "The longest one trajectory may take before it is left out.",
				Default: 300 * time.Second, Min: config.Bound(time.Second)},
			{Key: Temperature, Title: "Temperature", About: "How freely the helper model writes a summary.", Default: 0.3,
				Counts: config.Plain, Least: config.Num(0), Most: config.Num(2), Zero: "Most predictable", Advanced: true},
			{Key: Retries, Title: "Attempts", About: "How many times a summary is asked for before a stand-in takes the place.",
				Default: 3, Counts: "attempts", Least: config.Num(1), Advanced: true},
			{Key: Delay, Title: "Retry wait", About: "How long to wait before a summary is asked for again.", Default: 2 * time.Second,
				Help: "Each wait after the first is longer, with a little chance in it, up to half a minute.", Zero: "No wait",
				Min: config.Bound(0), Advanced: true},
			{Key: Notice, Title: "Summary notice", About: "Tell the model in the system message that results may be summarized.",
				Default: true, Advanced: true},
			{Key: NoticeText, Title: "Notice words", About: "The words the system message of a compressed trajectory gains.",
				Default: DefaultNotice, Advanced: true},
			{Key: Suffix, Title: "Name ending", About: "What the name of a compressed file or folder ends in.", Default: "_compressed",
				Advanced: true},
			{Key: Metrics, Title: "Metrics", About: "Write the metrics of every compression to a file beside what it wrote.", Default: true},
			{Key: PerTrajectory, Title: "Metrics in each", About: "Each compressed trajectory carries the metrics of itself.", Default: true,
				Advanced: true},
			{Key: MetricsFile, Title: "Metrics file", About: "The name of the metrics file of a compressed folder.",
				Default: "compression_metrics.json", Advanced: true},
		},
	}})
}
