package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// JobFolders expands and validates writable folder paths, requiring absolute or ~/ paths.
func JobFolders(folders []string) ([]string, error) {
	var out []string
	for _, folder := range folders {
		folder = fsx.ExpandHome(strings.TrimSpace(folder))
		if folder == "" {
			continue
		}
		if !filepath.IsAbs(folder) {
			return nil, errors.New("Writable folders must be absolute paths starting with / or ~")
		}
		out = append(out, filepath.Clean(folder))
	}
	return out, nil
}

// JobSettings returns session overrides for write_safe_root from folders, or nil if empty.
func JobSettings(folders []string) map[string]any {
	var written []string
	for _, folder := range folders {
		if folder = fsx.ExpandHome(strings.TrimSpace(folder)); folder != "" {
			written = append(written, folder)
		}
	}
	if len(written) == 0 {
		return nil
	}
	return map[string]any{WriteSafeRoot: strings.Join(written, string(os.PathListSeparator))}
}

const (
	Key = toolsconfig.Key + ".files"
	// ReadMaxChars is the character limit for one read_file call
	ReadMaxChars = Key + ".read_max_chars"
	// ProtectInstructions requires approval before editing agent instruction files such as AGENTS.md.
	ProtectInstructions = Key + ".protected_instruction_files"
	// ExtraInstructions adds file name patterns for agent instruction files.
	ExtraInstructions = Key + ".protected_instruction_extra_patterns"
	// WriteSafeRoot lists extra folders where file writes do not require approval.
	WriteSafeRoot = Key + ".write_safe_root"
	// NativeRead reads, writes and searches local files directly instead of through shell commands.
	NativeRead = Key + ".native_read"
	// StateGuard blocks overwrites unless the file was read in full and has not changed.
	StateGuard = Key + ".state_guard"
	// NoStateGuardEnv disables StateGuard for the current run.
	NoStateGuardEnv = "ICEBATH_DISABLE_FILE_STATE_GUARD"
)

// ReadChars is the default character limit per read_file call.
const ReadChars = 100_000
