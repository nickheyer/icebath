package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: toolsconfig.Key,
		Title:  "Checkpoints",
		About:  "File snapshots for /rollback",
		Order:  50,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Enabled", About: "Save a project checkpoint before file edits so /rollback can restore it.",
				Default: true, Env: []string{"ICEBATH_TUI_CHECKPOINTS"}},
			{Key: MaxSnapshots, Title: "Checkpoint limit", About: "Maximum checkpoints to keep per project.", Default: 20, Counts: "checkpoints",
				Least: config.Num(1)},
			{Key: Retention, Title: "Retention", About: "How long to retain a project's checkpoints after its latest save.", Default: 7 * 24 * time.Hour,
				Unit: 24 * time.Hour, Empty: true, Apply: config.Restart},
			{Key: AutoPrune, Title: "Cleanup", About: "Delete old checkpoints automatically when icebath starts.", Default: true,
				Apply: config.Restart},
			{Key: MaxTotalSize, Title: "Disk limit", About: "Total checkpoint storage limit before older checkpoints are deleted.",
				Help: "Always keeps the newest checkpoint for each project.", Default: 500, Empty: true, Counts: "MB", Least: config.Num(1),
				Advanced: true},
			{Key: MaxFileSize, Title: "File size limit", About: "Maximum file size to include in checkpoints.", Help: "Larger files are left out of checkpoints.",
				Default: 10, Empty: true, Counts: "MB", Least: config.Num(1), Advanced: true},
			{Key: MinInterval, Title: "Cleanup interval", About: "Minimum time between automatic cleanups.", Default: 24 * time.Hour, Unit: time.Hour,
				Apply: config.Restart, Advanced: true},
			{Key: GitTimeout, Title: "Timeout", About: "Maximum time for each checkpoint Git operation.",
				Default: 30 * time.Second, Min: config.Bound(10 * time.Second), Max: config.Bound(time.Minute),
				Env: []string{"ICEBATH_CHECKPOINT_TIMEOUT"}, Advanced: true},
		},
	}})
}
