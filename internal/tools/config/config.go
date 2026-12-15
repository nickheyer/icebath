package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

const (
	Key                 = "tools"
	Disabled            = Key + ".disabled"
	OutputMaxBytes      = Key + ".output.max_bytes"
	OutputMaxLineLength = Key + ".output.max_line_length"
	OutputMaxLines      = Key + ".output.max_lines"
	// RedactSecrets masks API keys and tokens in tool output before passing it to the model.
	RedactSecrets = Key + ".redact_secrets"
	// RedactPhones masks phone numbers in model replies and outgoing chat messages (logs and tool output always mask them).
	RedactPhones = Key + ".redact_phone_numbers"
	// TrustedWorkspaces lists directories where linters and checkers may run project-local toolchains.
	TrustedWorkspaces = Key + ".trusted_workspaces"
	// InlineDiffs controls whether file edits render as diffs in the transcript.
	InlineDiffs = Key + ".inline_diffs"
	// InlineImages selects the inline image rendering protocol (see pkg/pictures).
	InlineImages = Key + ".inline_images"
	// BudgetMCPResult sets the maximum MCP result size in characters before spilling to disk.
	BudgetMCPResult = Key + ".budget.mcp_result_size_chars"
	// EditApproval controls when the agent prompts before modifying files.
	EditApproval = Key + ".edit_approval"
	// WriteSafeRoot lists extra folders where file writes do not require approval.
	WriteSafeRoot = Key + ".files.write_safe_root"
	// MaxForeground sets the timeout ceiling above which commands run in the background.
	MaxForeground = Key + ".terminal.max_foreground_timeout"
	// Debug lists the tools and toolsets recorded to a JSON debug log per toolset and session.
	Debug = Key + ".debug"
)

// Tool search configuration keys.
const (
	Search              = Key + ".tool_search"
	SearchEnabled       = Search + ".enabled"
	SearchDefer         = Search + ".defer"
	SearchListed        = Search + ".listed"
	SearchListing       = Search + ".listing"
	SearchListingTokens = Search + ".listing_max_tokens"
	SearchMost          = Search + ".max_search_limit"
	SearchDefault       = Search + ".search_default_limit"
	SearchShare         = Search + ".threshold_pct"
)

// Toolset and per-place configuration keys.
const (
	// Toolsets maps custom toolset names to their member toolsets and tools.
	Toolsets = Key + ".toolsets"
	// Places maps place names to their base toolset and enabled/disabled overrides.
	Places = Key + ".platform_toolsets"
	// Held restricts the session to the toolsets listed in Only.
	Held = Key + ".held"
	Only = Key + ".only"
)

// Field keys inside custom toolset and place configuration entries.
const (
	SetAbout   = "about"
	SetMembers = "members"
	PlaceBase  = "toolset"
	PlaceOn    = "on"
	PlaceOff   = "off"
)

// Modes for tools.tool_search.enabled and tools.tool_search.listing.
const (
	SearchAuto = "auto"
	SearchOn   = "on"
	SearchOff  = "off"
)

// EditsOff, EditsAsk, EditsWorkspace and EditsSession are the tools.edit_approval values.
const (
	EditsOff       = "off"
	EditsAsk       = "ask"
	EditsWorkspace = "workspace_session"
	EditsSession   = "session"
)

// JobFolders expands and validates writable folder paths, requiring absolute or ~/ paths.
// Relative paths are rejected with a platform-appropriate full path example.
func JobFolders(folders []string) ([]string, error) {
	var out []string
	for _, folder := range folders {
		folder = fsx.ExpandHome(strings.TrimSpace(folder))
		if folder == "" {
			continue
		}
		if !filepath.IsAbs(folder) {
			return nil, fmt.Errorf("Writable folder %s must be an absolute path, such as %s or a path starting with ~.", folder,
				absoluteExample())
		}
		out = append(out, filepath.Clean(folder))
	}
	return out, nil
}

// absoluteExample returns a sample absolute path formatted for the current OS.
func absoluteExample() string {
	if runtime.GOOS == "windows" {
		return `C:\work\project`
	}
	return "/srv/project"
}

// JobSettings returns session overrides for WriteSafeRoot from folders, or nil when no folders are specified.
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
