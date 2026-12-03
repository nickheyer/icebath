package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// JobFolders checks the Writable folders a job keeps, each a full path, ~ written out.
func JobFolders(folders []string) ([]string, error) {
	var out []string
	for _, folder := range folders {
		folder = fsx.ExpandHome(strings.TrimSpace(folder))
		if folder == "" {
			continue
		}
		if !filepath.IsAbs(folder) {
			return nil, errors.New("Writable folders: a full path starting with / or ~")
		}
		out = append(out, filepath.Clean(folder))
	}
	return out, nil
}

// JobSettings returns the session settings for a job's Writable folders, or nil when the job lists none.
// A folder that is not a full path goes in too, so the file tools fence the run to its session's folder.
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
	// Most characters one read_file call returns
	ReadMaxChars = Key + ".read_max_chars"
	// Ask before edits of files that steer agents, such as AGENTS.md
	ProtectInstructions = Key + ".protected_instruction_files"
	// More file name patterns of files that steer agents
	ExtraInstructions = Key + ".protected_instruction_extra_patterns"
	// WriteSafeRoot lists the folders written without asking besides the session's folder.
	WriteSafeRoot = Key + ".write_safe_root"
	// Files of this machine read, written and searched directly rather than through shell commands
	NativeRead = Key + ".native_read"
	// Refuses a write to a file the agent has not read in full or that changed since it read it
	StateGuard = Key + ".state_guard"
	// Variable that turns the stale write guard off for a run, whatever the setting says
	NoStateGuardEnv = "ICEBATH_DISABLE_FILE_STATE_GUARD"
)

// Characters one read returns where no profile says otherwise: the default of the read limit setting
const ReadChars = 100_000
