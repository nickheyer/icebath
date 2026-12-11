package config

const (
	Key = "diagnostics"
	// CPUProfile is the file path where CPU usage is profiled while running (disabled when blank).
	CPUProfile = Key + ".cpu_profile"
	// Watch enables memory growth warnings, cache shedding, and clean shutdown before out-of-memory kills.
	Watch = Key + ".watch"
	// MemoryHigh sets the live-heap threshold in bytes for cache shedding and dumps (defaults to 70% of the memory budget when 0).
	MemoryHigh = Key + ".memory_high"
	// DumpFolder sets the directory for memory dumps (defaults to Heapdumps inside the settings directory).
	DumpFolder = Key + ".dump_folder"
	// DumpProfiles includes full heap profiles in automatic memory dumps.
	DumpProfiles = Key + ".dump_profiles"
	// DumpSpace caps total dump storage in bytes before oldest dumps are deleted (always preserving the newest).
	DumpSpace = Key + ".dump_space"
	// DumpPause sets the minimum interval between automatic high-threshold dumps.
	DumpPause = Key + ".dump_pause"
	// DumpAtStart writes a memory dump at startup.
	DumpAtStart = Key + ".dump_at_start"
	// ShutdownGrace is the time a stop may take beyond the run drain before the shutdown watchdog dumps goroutines and forces the exit
	// (zero turns the watchdog off).
	ShutdownGrace = Key + ".shutdown_grace"
	// Liveness turns on the watchdog that ends a server which stops answering its own liveness probe, so its service manager restarts it.
	Liveness = Key + ".liveness_watchdog"
	// LivenessEvery is the time between liveness checks, LivenessTimeout the longest wait for one answer, and LivenessStrikes the number
	// of missed answers in a row that ends the server.
	LivenessEvery   = Key + ".liveness_interval"
	LivenessTimeout = Key + ".liveness_timeout"
	LivenessStrikes = Key + ".liveness_strikes"
)

// Environment variable overrides for diagnostics settings.
const (
	CPUProfileVariable   = "ICEBATH_CPUPROFILE"
	DumpFolderVariable   = "ICEBATH_HEAPDUMP_DIR"
	DumpProfilesVariable = "ICEBATH_AUTO_HEAPDUMP"
	DumpSpaceVariable    = "ICEBATH_HEAPDUMP_MAX_BYTES"
	DumpPauseVariable    = "ICEBATH_AUTO_HEAPDUMP_COOLDOWN_MS"
	DumpAtStartVariable  = "ICEBATH_HEAPDUMP_ON_START"
)

// Heapdumps is the default subdirectory name for memory dumps.
const Heapdumps = "heapdumps"
