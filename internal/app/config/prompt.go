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
		About:  "Long pastes and messages put aside",
		Order:  70,
		Into:   config.GeneralKey,
		Settings: []config.Setting{
			{Key: FoldLines, Title: "Fold pastes from", About: "A paste of this many lines or more shows as one short chip.",
				Help:    "The paste goes whole with the message. The paste key unfolds a chip to read or change it.",
				Default: cards.DefaultFoldLines, Counts: "lines", Zero: "Never by lines", Least: config.Num(0)},
			{Key: FoldCharacters, Title: "Fold long pastes", About: "A paste of this many characters or more shows as one short chip.",
				Default: cards.DefaultFoldCharacters, Counts: "characters", Zero: "Never by size", Least: config.Num(0)},
			{Key: StashReturn, Title: "Bring back after send", About: "Bring back the message put aside last once the next one is sent.",
				Help: "Off leaves it put aside until you press the stash key or type /stash.", Default: false},
		},
	}}
}
