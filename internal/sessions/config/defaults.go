package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// FreshnessDefault is the fallback age limit for resuming interrupted replies.
// It exceeds runner.idle_limit's 30-minute default so long interrupted replies still resume.
const FreshnessDefault = 60 * time.Minute

func Register(cfg *config.Config, stores func() []config.Option) {
	cfg.Register(config.Sections{
		{
			Key:    Key,
			Global: true,
			Title:  "Session storage",
			About:  "Cleanup, archiving and session limits",
			Group:  config.GroupSessions,
			Order:  10,
			Settings: []config.Setting{
				{Key: AutoPrune, Title: "Automatic cleanup", About: "Delete old, unused sessions at server startup.",
					Help: "Preserves pinned and open sessions. Runs no more often than Cleanup interval.", Default: false, Slash: "autoprune",
					Apply: config.Restart},
				{Key: RetentionDays, Title: "Session retention", About: "Delete sessions after this much inactivity.",
					Help: "Requires Automatic cleanup.", Default: 90 * 24 * time.Hour, Unit: 24 * time.Hour,
					Min: config.Bound(0), DefaultBelow: true, Apply: config.Restart},
				{Key: AutoArchive, Title: "Automatic archiving", About: "Archive idle sessions at server startup.",
					Help: "Pinned sessions are never archived.", Default: false, Apply: config.Restart},
				{Key: AutoArchiveDays, Title: "Archive threshold", About: "Archive sessions after this much inactivity.",
					Help: "Requires Automatic archiving.", Default: 3 * 24 * time.Hour, Unit: 24 * time.Hour,
					Apply: config.Restart},
				{Key: ShowSubagents, Title: "Show subagents", About: "Include subagent sessions in session lists.", Default: false},
				{Key: TerminalContinue, Title: "Remember sessions", About: "Remember the last session in each terminal.", Default: true,
					Clients: []string{config.ClientTUI, config.ClientCLI}},
				{Key: ResumeLast, Title: "Resume latest", About: "Resume the latest session for the profile at startup.",
					Help: "An explicitly requested session takes priority.", Default: false},
				{Key: Store, Title: "Storage", About: "Session storage engine.", Default: "sqlite", Options: stores, Apply: config.Restart,
					Advanced: true},
				{Key: PruneAsk, Title: "Disk cleanup reminder", About: "Time before asking again to free disk space by deleting old sessions.", Default: "",
					Internal: true},
				{Key: VacuumAfterPrune, Title: "Compact after cleanup", About: "Shrink the session database after old sessions are deleted.", Default: true,
					Apply: config.Restart, Advanced: true},
				{Key: MinVacuumIntervalDays, Title: "Compaction interval", About: "Minimum time between database compactions.",
					Default: 30 * 24 * time.Hour, Unit: 24 * time.Hour, Apply: config.Restart, Advanced: true},
				{Key: MinIntervalHours, Title: "Cleanup interval", About: "Minimum time between automatic cleanups.", Default: 24 * time.Hour,
					Unit: time.Hour, Apply: config.Restart, Advanced: true},
				{Key: KeptAfterWindow, Title: "Keep after closing", About: "Time to keep a closed session in memory before dropping it.",
					Default: 20 * time.Second, Empty: true, Advanced: true},
				{Key: KeptAfterReply, Title: "Reply close delay", About: "How long a session stays open after a reply without an active client.",
					Default: 10 * time.Minute, Empty: true, Advanced: true},
				{Key: MaxOpenPerTerminal, Title: "Max open per client", About: "Maximum live sessions kept open for each connected client.",
					Help: "An editor counts as one client. New sessions are blocked at this limit.", Default: 12, Counts: "sessions",
					Least: config.Num(1), Advanced: true},
				{Key: MaxLivePerProfile, Title: "Profile session limit", About: "Maximum open sessions per profile across instances sharing these settings.",
					Help: "New sessions are blocked at this limit.", Default: 16, Counts: "sessions", Least: config.Num(1), Advanced: true},
				{Key: MaxLive, Title: "Total session limit", About: "Maximum open sessions across instances sharing these settings.",
					Help: "At the limit, the longest-idle sessions close first.", Default: 16, Empty: true, Counts: "sessions", Advanced: true},
				{Key: MaxConcurrent, Title: "Reply concurrency", About: "Maximum sessions replying at once.", Default: 0, Empty: true,
					Counts: "sessions", Advanced: true},
				{Key: MaxResumeMessages, Title: "Reopen limit", About: "Maximum message count for reopening a session.", Default: 20000,
					Empty: true, Counts: "messages", Advanced: true},
				{Key: MaxExportMessages, Title: "Export limit", About: "Maximum message count for JSON export.",
					Help: "A Markdown export has no limit.", Default: 20000, Empty: true, Counts: "messages", Advanced: true},
			},
		},
	})
	cfg.Register(config.Sections{
		{
			Key:    AutoContinue,
			Parent: Key,
			Title:  "Interrupted replies",
			About:  "Resume replies interrupted by a server shutdown",
			Order:  10,
			Settings: []config.Setting{
				{Key: AutoContinueEnabled, Title: "Resume replies", About: "Automatically resume replies interrupted by a server shutdown.", Default: true,
					Apply: config.Restart},
				{Key: AutoContinueFreshness, Title: "Resume within", About: "Maximum reply age for automatic recovery.", Default: FreshnessDefault,
					Unit: time.Minute, Apply: config.Restart},
				{Key: AutoContinueAttempts, Title: "Attempts", About: "Maximum recovery attempts per interrupted reply.", Default: 2,
					Counts: "tries", Apply: config.Restart},
			},
		},
	})
}
