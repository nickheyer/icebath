package config

import sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"

const (
	Key  = sessionsconfig.Key + ".sqlite"
	Path = Key + ".path"
	// JournalMode selects how SQLite writes to disk: "wal" or "delete".
	JournalMode = Key + ".journal_mode"
	// Connection pragma settings; empty uses the SQLite default.
	JournalSizeLimit  = Key + ".journal_size_limit"
	WALAutocheckpoint = Key + ".wal_autocheckpoint"
	CacheSize         = Key + ".cache_size"
	MmapSize          = Key + ".mmap_size"
	TempStore         = Key + ".temp_store"
	Synchronous       = Key + ".synchronous"
	// CJKFTS enables trigram full-text search for Chinese, Japanese, and Korean text.
	CJKFTS = Key + ".cjk_fts"
	// FTSOptimizeNotice controls the reminder to finish an interrupted FTS rebuild on large databases.
	FTSOptimizeNotice = Key + ".fts_optimize_notice"
	// SearchSlowMS logs search queries slower than this threshold in milliseconds.
	SearchSlowMS = Key + ".search_slow_ms"
)

const (
	WAL    = "wal"
	Delete = "delete"
	Advise = "advise"
	Off    = "off"
)
