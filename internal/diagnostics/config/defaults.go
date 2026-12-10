package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Global: true,
		Title:  "Diagnostics",
		About:  "Performance profiles and memory dumps",
		Group:  config.GroupApp,
		Order:  65,
		Settings: []config.Setting{
			{Key: Watch, Title: "Memory monitor", About: "Monitor memory growth and prevent abrupt out-of-memory termination.",
				Help: "At 70% of the memory limit, or at Cache limit when set, clear caches and save a dump. At 88%, or about a quarter " +
					"above a higher Cache limit, save a dump and shut down cleanly.", Default: true},
			{Key: MemoryHigh, Title: "Cache limit", About: "Live memory at which caches are cleared and a dump is saved.",
				Help: "Leave blank to use 70% of the memory limit.", Default: int64(0), Empty: true, Counts: config.Bytes,
				Least: config.Num(64 << 20), Advanced: true},
			{Key: DumpFolder, Title: "Dump folder", About: "Folder for memory dumps.", Default: Heapdumps,
				Env: []string{DumpFolderVariable}, Path: &config.Path{Kind: config.PathFolder, InSettings: true}, Advanced: true},
			{Key: DumpProfiles, Title: "Heap profiles", About: "Include full heap profiles in automatic memory dumps.",
				Help: "Full profiles can be large. /heapdump always includes one.", Default: false,
				Env: []string{DumpProfilesVariable}, Advanced: true},
			{Key: DumpSpace, Title: "Storage limit", About: "Maximum dump storage before the oldest files are deleted.",
				Help: "The newest dump is always preserved.", Default: int64(2 << 30), Counts: config.Bytes, Least: config.Num(1),
				Env: []string{DumpSpaceVariable}, Advanced: true},
			{Key: DumpPause, Title: "Dump interval", About: "Minimum time between automatic memory dumps.",
				Help: "Does not delay the final dump before an out-of-memory shutdown.", Default: 10 * time.Minute,
				Unit: time.Millisecond, Min: config.Bound(0), Env: []string{DumpPauseVariable}, Advanced: true},
			{Key: DumpAtStart, Title: "Startup dump", About: "Save a memory dump at startup.", Default: false,
				Env: []string{DumpAtStartVariable}, Apply: config.Restart, Advanced: true},
			{Key: CPUProfile, Title: "CPU profile", About: "File for recording CPU usage while icebath runs.",
				Help:    "Read with go tool pprof. Saved every two seconds so data remains available after forced termination.",
				Default: "", Empty: true, Env: []string{CPUProfileVariable}, Path: &config.Path{Kind: config.PathFile},
				Apply: config.Restart, Advanced: true},
		},
	}})
}
