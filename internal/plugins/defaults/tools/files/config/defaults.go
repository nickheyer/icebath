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
		About:  "File reads and writes, and files that need your approval",
		Order:  20,
		Settings: []config.Setting{
			{Key: ProtectInstructions, Title: "Protect", About: "Ask before the agent edits the instruction files that steer agents.",
				Help: "Covers AGENTS.md, CLAUDE.md, SOUL.md and .cursorrules.", Default: true},
			{Key: ExtraInstructions, Title: "Protected", About: "More file names that the agent must ask about before it edits them.",
				Help: "Patterns where * stands for anything.", Default: []string{}, Split: config.SplitLines},
			{Key: WriteSafeRoot, Title: "Writable", About: "Extra folders that the file tools change without asking, besides the session's folder.",
				Help:    "Separate several folders as in PATH. Once set, a change elsewhere asks or, where Edit approval never asks, is refused.",
				Default: "", Empty: true,
				Env: []string{"ICEBATH_WRITE_SAFE_ROOT"}, Path: &config.Path{Kind: config.PathFolder, Several: true}},
			{Key: ReadMaxChars, Title: "Limit", About: "The most text that one file read returns.",
				Help: "A longer read stops at a whole line, and the agent reads on from there.", Default: ReadChars, Counts: "characters", Least: config.Num(1),
				Advanced: true},
			{Key: NativeRead, Title: "Direct", About: "Read, write and search files on this computer directly instead of through commands.",
				Default: true, Env: []string{"ICEBATH_NATIVE_FILE_READ"}, Advanced: true},
			{Key: StateGuard, Title: "Freshness", About: "Stop the agent from replacing a file it has not read in full, or one that changed since.",
				Help: "The variable " + NoStateGuardEnv + " turns this off for a run.", Default: true, Advanced: true},
		},
	}})
}
