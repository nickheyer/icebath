package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// A day, the unit the ages of the rules are counted in
const day = 24 * time.Hour

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Disk cleanup",
		About: "Clean up temporary files created by the agent",
		Group: config.GroupSessions,
		Order: 70,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Tracking", About: "Track agent-created temporary files for scheduled cleanup.",
				Help: "Limited to agent-created files in the folders below. Excludes files you modified and Git-tracked files.", Default: false},
			{Key: SessionEnd, Title: "Clean after replies", About: "Delete temporary test files after the reply that created them.",
				Default: true},
			{Key: Every, Title: "Cleanup interval", About: "How often to run automatic cleanup.", Default: day, Empty: true},
			{Key: TempAge, Title: "Temporary file retention", About: "Delete temporary files and caches after this age.",
				Default: 7 * day, Advanced: true},
			{Key: CronAge, Title: "Job output retention", About: "Delete scheduled-job output after this age.",
				Default: 14 * day, Advanced: true},
			{Key: ResearchAge, Title: "Research retention", About: "Ask to delete saved research after this age.",
				Default: 30 * day, Advanced: true},
			{Key: BrowserAge, Title: "Browser profile retention", About: "Ask to delete agent-created browser profiles after this age.",
				Default: 14 * day, Advanced: true},
			{Key: LargeSize, Title: "Approval threshold", About: "Require approval to delete files larger than this.", Default: 500 << 20,
				Counts: config.Bytes, Least: config.Num(0), Advanced: true},
			{Key: Folders, Title: "Additional folders", About: "Additional folders eligible for cleanup, beyond the profile and temporary folders.",
				Help: "Only agent-created files are tracked. Folders containing your home folder are excluded.", Default: []string{},
				Split: config.SplitLines, Entry: &config.Entry{Noun: "folder"}},
			{Key: Sessions, Title: "Session folders", About: "Also clean agent-created temporary test files in session working folders.",
				Help: "Git-tracked files are excluded.", Default: false},
			{Key: Checkpoints, Title: "Checkpoint first", About: "Save a checkpoint before deleting files so /rollback can restore them.",
				Default: true},
		},
	}})
}
