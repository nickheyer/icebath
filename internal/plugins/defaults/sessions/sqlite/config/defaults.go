package config

import (
	"path/filepath"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: sessionsconfig.Key,
		Title:  "SQLite",
		About:  "SQLite session storage",
		Order:  20,
		Settings: []config.Setting{
			{Key: CJKFTS, Title: "East Asian search", About: "Enable search for Chinese, Japanese, and Korean text.", Default: true,
				Apply: config.Restart},
			{Key: Path, Title: "Database file", About: "Session database file.", Default: filepath.Join(cfg.Dir(), "sessions.db"), Apply: config.Restart,
				Path:     &config.Path{Kind: config.PathFile},
				Advanced: true},
			{Key: JournalMode, Title: "Journal mode", About: "How the database writes changes to disk.", Default: WAL,
				Help: "Use Delete on network drives. Existing WAL databases keep that mode until changed through Journal mode in /storage.",
				Options: config.Options(
					config.Option{Value: WAL, Title: "Write-ahead log", About: "Faster; readers do not block on writes"},
					config.Option{Value: Delete, Title: "Delete", About: "Compatible with network drives"},
				), Apply: config.Restart, Advanced: true},
			{Key: Synchronous, Title: "Write safety", About: "Disk synchronization policy for database writes.",
				Help: "macOS always uses Full or Extra.", Default: "FULL", Options: config.Options(
					config.Option{Value: "OFF", Title: "Off", About: "Fastest, a crash may lose data"},
					config.Option{Value: "NORMAL", Title: "Normal", About: "Safe in most crashes"},
					config.Option{Value: "FULL", Title: "Full", About: "Waits for every write"},
					config.Option{Value: "EXTRA", Title: "Extra", About: "Also waits for the journal"},
				), Apply: config.Restart, Advanced: true},
			{Key: JournalSizeLimit, Title: "Journal size limit", About: "Maximum journal size after cleanup.",
				Help: "Enter a whole number of bytes.", Default: "", Empty: true, Apply: config.Restart, Advanced: true},
			{Key: WALAutocheckpoint, Title: "Checkpoint interval", About: "Pages written before an automatic WAL checkpoint.",
				Help: "Enter a whole number of pages.", Default: "", Empty: true, Apply: config.Restart, Advanced: true},
			{Key: CacheSize, Title: "Memory cache", About: "Cache size for recent database pages.",
				Help: "Positive values count pages; negative values specify KiB.", Default: "", Empty: true, Apply: config.Restart, Advanced: true},
			{Key: MmapSize, Title: "Memory map size", About: "Maximum database size to access through memory mapping.",
				Help: "Enter bytes as a whole number. Set 0 to disable memory mapping.", Default: "", Empty: true, Apply: config.Restart, Advanced: true},
			{Key: TempStore, Title: "Temporary tables", About: "Where the database keeps temporary tables.", Default: "0", Options: config.Options(
				config.Option{Value: "0", Title: "Default", About: "Use the SQLite build default"},
				config.Option{Value: "1", Title: "File"},
				config.Option{Value: "2", Title: "Memory"},
			), Apply: config.Restart, Advanced: true},
			{Key: FTSOptimizeNotice, Title: "Rebuild reminder", About: "Remind you about interrupted search index rebuilds.",
				Default: Advise, Options: config.Options(
					config.Option{Value: Advise, Title: "Enabled", About: "When the database is larger than 512 MB"},
					config.Option{Value: Off, Title: "Off"},
				), Apply: config.Restart, Advanced: true},
			{Key: SearchSlowMS, Title: "Slow search log", About: "Log searches that take longer than this.", Default: time.Second,
				Unit: time.Millisecond, Advanced: true},
		},
	}})
}
