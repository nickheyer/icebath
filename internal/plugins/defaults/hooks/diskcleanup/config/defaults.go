package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/diskcleanup/v1/diskcleanupv1connect"
)

// day is 24 hours, used as the retention period unit.
const day = 24 * time.Hour

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Disk cleanup",
		About: "Agent-created temporary files",
		Group: config.GroupSessions,
		Order: 70,
		Domain: &config.Domain{
			Domain:  Key,
			Service: diskcleanupv1connect.DiskCleanupServiceName,
			RPCs:    []string{"Status", "Watch", "Run", "Track", "Forget", "Delete", "Command"},
			Label:   "Disk cleanup",
		},
		Settings: []config.Setting{
			{Key: Enabled, Title: "Tracking", About: "Track agent-created temporary files for scheduled cleanup.",
				Help: "Covers files the agent creates in the profile folder, icebath- entries in the temporary folder and Additional folders. " +
					"Files you changed and Git-tracked files are never deleted.", Default: false},
			{Key: SessionEnd, Title: "Clean after replies", About: "Delete temporary test files after the reply that created them.",
				Default: true},
			{Key: Every, Title: "Cleanup interval", About: "How often to run automatic cleanup.",
				Help: "Leave it blank to clean only after replies and when you ask with /disk-cleanup run.", Default: day, Empty: true},
			{Key: TempAge, Title: "Temporary file retention", About: "Delete temporary files and caches after this age.",
				Default: 7 * day, Advanced: true},
			{Key: CronAge, Title: "Job output retention", About: "Delete scheduled-job output after this age.",
				Default: 14 * day, Advanced: true},
			{Key: ResearchAge, Title: "Research retention", About: "Ask to delete saved research after this age.",
				Default: 30 * day, Advanced: true},
			{Key: BrowserAge, Title: "Browser profile retention", About: "Ask to delete agent-created browser profiles after this age.",
				Default: 14 * day, Advanced: true},
			{Key: LargeSize, Title: "Approval threshold", About: "Require approval to delete files larger than this.",
				Help: "0 turns the size check off.", Default: 500 << 20, Counts: config.Bytes, Least: config.Num(0),
				Advanced: true},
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
