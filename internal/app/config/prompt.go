package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// Settings of the box a message is typed in: how long a paste is before it folds into a chip, by its lines and by its characters, and
// whether the message put aside last comes back once the next one is sent
const (
	Prompt         = Key + ".prompt"
	FoldLines      = Prompt + ".fold_lines"
	FoldCharacters = Prompt + ".fold_characters"
	StashReturn    = Prompt + ".stash_return"
)

// Section of the box a message is typed in, folded into General
func prompt() config.Sections {
	return config.Sections{{
		Key:    Prompt,
		Parent: Key,
		Title:  "Message box",
		About:  "Pasted text and saved drafts",
		Order:  70,
		Into:   config.GeneralKey,
		Settings: []config.Setting{
			{Key: FoldLines, Title: "Paste line threshold", About: "Collapse pasted text at this line count.",
				Help:    "The full text is sent. Use the paste key to expand and edit it.",
				Default: cards.DefaultFoldLines, Counts: "lines", Empty: true, Least: config.Num(1)},
			{Key: FoldCharacters, Title: "Paste character threshold", About: "Collapse pasted text at this character count.",
				Default: cards.DefaultFoldCharacters, Counts: "characters", Empty: true, Least: config.Num(1)},
			{Key: StashReturn, Title: "Restore draft", About: "Restore the latest draft after sending a message.",
				Help: "When disabled, restore it with the stash key or /stash.", Default: false},
		},
	}}
}
