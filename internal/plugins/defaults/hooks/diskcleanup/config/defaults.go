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
		About: "Tidy away the files the agent made for a moment",
		Group: config.GroupSessions,
		Order: 70,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Tracking", About: "Track the throwaway files the agent makes and delete them once they are due.",
				Help: "Only files the agent made in the folders below, never ones you changed since or ones a git repository tracks.", Default: false},
			{Key: SessionEnd, Title: "Clean per reply", About: "Delete the test files the agent made as soon as the reply that made them ends.",
				Default: true},
			{Key: Every, Title: "Clean every", About: "How often the files that are due are deleted by themselves.", Default: day, Empty: true},
			{Key: TempAge, Title: "Temporary files after", About: "How old a temporary file or cache the agent made is before it goes.",
				Default: 7 * day, Advanced: true},
			{Key: CronAge, Title: "Job output after", About: "How old output of a scheduled job the agent made is before it goes.",
				Default: 14 * day, Advanced: true},
			{Key: ResearchAge, Title: "Research after", About: "How old research the agent saved is before a run asks to delete it.",
				Default: 30 * day, Advanced: true},
			{Key: BrowserAge, Title: "Browser profiles after", About: "How old a browser profile the agent made is before a run asks to delete it.",
				Default: 14 * day, Advanced: true},
			{Key: LargeSize, Title: "Ask above", About: "Files larger than this are deleted only once you say so.", Default: 500 << 20,
				Counts: config.Bytes, Least: config.Num(0), Advanced: true},
			{Key: Folders, Title: "More folders", About: "Folders beside the profile and the temporary folder that it may clean in.",
				Help: "Only what the agent made there is tracked. A folder that holds your home folder is never taken.", Default: []string{},
				Split: config.SplitLines, Entry: &config.Entry{Noun: "folder"}},
			{Key: Sessions, Title: "Session folders", About: "Also clean the test files the agent made in the folders sessions work in.",
				Help: "Files a git repository tracks are never touched.", Default: false},
			{Key: Checkpoints, Title: "Snapshot first", About: "Take a checkpoint before deleting, so /rollback can bring files back.",
				Default: true},
		},
	}})
}
