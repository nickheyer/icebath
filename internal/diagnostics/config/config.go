package config

const (
	Key = "diagnostics"
	// File the processor time of each icebath process is profiled into while it runs, none when empty
	CPUProfile = Key + ".cpu_profile"
	// The memory watch: a warning on fast growth, caches let go of and a dump at the high level, a dump and an end at the last one
	Watch = Key + ".watch"
	// Live heap in bytes at which the memory watch clears caches and writes a dump, 70% of the memory limit when 0
	MemoryHigh = Key + ".memory_high"
	// Folder the memory dumps go to, the dumps folder of the settings folder when empty
	DumpFolder = Key + ".dump_folder"
	// Automatic dumps write the heap profile beside the memory facts
	DumpProfiles = Key + ".dump_profiles"
	// Bytes the dumps may take before the oldest are deleted, the newest always kept
	DumpSpace = Key + ".dump_space"
	// Least time between two automatic dumps of the high level
	DumpPause = Key + ".dump_pause"
	// A dump is written as the process starts
	DumpAtStart = Key + ".dump_at_start"
)

// Variables that set them, as alpha's
const (
	CPUProfileVariable   = "ICEBATH_CPUPROFILE"
	DumpFolderVariable   = "ICEBATH_HEAPDUMP_DIR"
	DumpProfilesVariable = "ICEBATH_AUTO_HEAPDUMP"
	DumpSpaceVariable    = "ICEBATH_HEAPDUMP_MAX_BYTES"
	DumpPauseVariable    = "ICEBATH_AUTO_HEAPDUMP_COOLDOWN_MS"
	DumpAtStartVariable  = "ICEBATH_HEAPDUMP_ON_START"
)

// Folder of the settings folder the memory dumps go to when Dump folder names none
const Heapdumps = "heapdumps"
