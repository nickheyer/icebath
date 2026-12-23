package config

import (
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

const (
	Key = toolsconfig.Key + ".files"
	// ReadMaxChars is the character limit for one read_file call
	ReadMaxChars = Key + ".read_max_chars"
	// ProtectInstructions requires approval before editing agent instruction files such as AGENTS.md.
	ProtectInstructions = Key + ".protected_instruction_files"
	// ExtraInstructions adds file name patterns for agent instruction files.
	ExtraInstructions = Key + ".protected_instruction_extra_patterns"
	// NativeRead reads, writes and searches local files directly instead of through shell commands.
	NativeRead = Key + ".native_read"
	// StateGuard blocks overwrites unless the file was read in full and has not changed.
	StateGuard = Key + ".state_guard"
	// NoStateGuardEnv disables StateGuard for the current run.
	NoStateGuardEnv = "ICEBATH_DISABLE_FILE_STATE_GUARD"
)

// ReadChars is the default character limit per read_file call.
const ReadChars = 100_000
