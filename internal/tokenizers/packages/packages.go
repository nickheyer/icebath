package packages

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/tokenizers"
)

// kept exposes cached tokenizers to the package manager so users can inspect, verify, and remove them.
type kept struct {
	tokenizers *tokenizers.Tokenizers
}

func Register(host *packages.Packages, tk *tokenizers.Tokenizers) {
	host.Register(kept{tokenizers: tk})
}

func (kept) Packages() []packages.Package { return nil }

func (kept) Extras() []packages.Extra { return nil }

// Keepings returns package manager entries for all cached tokenizers.
func (k kept) Keepings(*config.Config) []packages.Keeping {
	var out []packages.Keeping
	for _, held := range k.tokenizers.Kept() {
		about := "Tokenizer for " + held.Title() + " models for exact token counting."
		if held.Encoding {
			about = "Tiktoken encoding " + held.Title() + " for exact token counting."
		}
		out = append(out, packages.Keeping{Name: "tokenizer:" + held.Title(), Title: "Tokenizer " + held.Title(), About: about,
			Feature: "Tokenizers", Size: held.Size,
			Check:  func() []string { return k.tokenizers.Problems(held) },
			Remove: func() error { return k.tokenizers.Remove(held) }})
	}
	return out
}
