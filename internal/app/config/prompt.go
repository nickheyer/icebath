package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/pasted"
)

// Message box settings for paste collapsing and draft restoration.
const (
	Prompt         = Key + ".prompt"
	FoldLines      = Prompt + ".fold_lines"
	FoldCharacters = Prompt + ".fold_characters"
	StashReturn    = Prompt + ".stash_return"
)

// prompt returns the Message box section folded into General.
func prompt() config.Sections {
	return config.Sections{{
		Key:     Prompt,
		Parent:  Key,
		Title:   "Message box",
		About:   "Pasted text and saved drafts",
		Order:   70,
		Into:    config.GeneralKey,
		Clients: []string{config.ClientTUI},
		Settings: []config.Setting{
			{Key: FoldLines, Title: "Paste line threshold", About: "Collapse pasted text at this line count.",
				Help:    "The full text is sent. Use the paste key to expand and edit it.",
				Default: pasted.DefaultFoldLines, Counts: "lines", Empty: true, Least: config.Num(1)},
			{Key: FoldCharacters, Title: "Paste character threshold", About: "Collapse pasted text at this character count.",
				Default: pasted.DefaultFoldCharacters, Counts: "characters", Empty: true, Least: config.Num(1)},
			{Key: StashReturn, Title: "Restore draft", About: "Restore the latest draft after sending a message.",
				Help: "When disabled, restore it with the stash key or /stash.", Default: false},
		},
	}}
}
