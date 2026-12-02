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
		About:  "Profiles and memory dumps that show what slows icebath",
		Group:  config.GroupApp,
		Order:  65,
		Settings: []config.Setting{
			{Key: Watch, Title: "Memory watch", About: "Warn as memory grows fast, and act before the system ends icebath for lack of it.",
				Help: "Caches go and a dump is written at 70% of the memory icebath may use. At 88% icebath writes a dump and ends itself " +
					"cleanly.", Default: true},
			{Key: DumpFolder, Title: "Dump folder", About: "The folder memory dumps go to.", Default: "", Zero: "The heapdumps folder",
				Env: []string{DumpFolderVariable}, Path: &config.Path{Kind: config.PathFolder}, Advanced: true},
			{Key: DumpProfiles, Title: "Heap profiles", About: "Have automatic dumps write the whole heap profile, not only the memory facts.",
				Help: "The profile of a large heap takes much disk space. /heapdump always writes one.", Default: false,
				Env: []string{DumpProfilesVariable}, Advanced: true},
			{Key: DumpSpace, Title: "Dump space", About: "How much space the dumps may take before the oldest are deleted.",
				Help: "The newest dump is always kept.", Default: int64(2 << 30), Counts: config.Bytes, Least: config.Num(1),
				Env: []string{DumpSpaceVariable}, Advanced: true},
			{Key: DumpPause, Title: "Pause between dumps", About: "The shortest wait between two dumps the memory watch writes.",
				Help: "The dump written before icebath ends for lack of memory is never held back.", Default: 10 * time.Minute,
				Unit: time.Millisecond, Zero: "No pause", Min: config.Bound(0), Env: []string{DumpPauseVariable}, Advanced: true},
			{Key: DumpAtStart, Title: "Dump at start", About: "Write a memory dump as soon as icebath starts.", Default: false,
				Env: []string{DumpAtStartVariable}, Apply: config.Restart, Advanced: true},
			{Key: CPUProfile, Title: "CPU profile", About: "A file the processor time of icebath is profiled into while it runs.",
				Help:    "Read it with go tool pprof. It is whole every two seconds, so a process that was killed leaves one too.",
				Default: "", Zero: "None", Env: []string{CPUProfileVariable}, Path: &config.Path{Kind: config.PathFile},
				Apply: config.Restart, Advanced: true},
		},
	}})
}
