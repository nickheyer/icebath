package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: toolsconfig.Key,
		Title:  "Files",
		About:  "File access and edit approval",
		Order:  20,
		Settings: []config.Setting{
			{Key: ProtectInstructions, Title: "Protect instructions", About: "Require approval to edit agent instruction files.",
				Help: "Covers AGENTS.md, CLAUDE.md, SOUL.md and .cursorrules.", Default: true},
			{Key: ExtraInstructions, Title: "Protected files", About: "Additional files that require edit approval.",
				Help: "Use filename patterns with * wildcards.", Default: []string{}, Split: config.SplitLines},
			{Key: WriteSafeRoot, Title: "Writable folders", About: "Additional folders the file tools can edit without approval.",
				Help:    "Use the PATH separator between folders. Edits outside these folders require approval, or are blocked if approval prompts are disabled.",
				Default: "", Empty: true,
				Env: []string{"ICEBATH_WRITE_SAFE_ROOT"}, Path: &config.Path{Kind: config.PathFolder, Several: true}},
			{Key: ReadMaxChars, Title: "Read limit", About: "Maximum characters returned by a file read.",
				Help: "Longer reads stop at a line boundary so the agent can continue from there.", Default: ReadChars, Counts: "characters", Least: config.Num(1),
				Advanced: true},
			{Key: NativeRead, Title: "Native access", About: "Use native file access for local reads, writes, and searches.",
				Default: true, Env: []string{"ICEBATH_NATIVE_FILE_READ"}, Advanced: true},
			{Key: StateGuard, Title: "Overwrite protection", About: "Block overwrites unless the agent has read the full file and it has not changed since.",
				Help: "Set " + NoStateGuardEnv + " to disable this for a run.", Default: true, Advanced: true},
		},
	}})
}
