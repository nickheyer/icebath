package packages

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

// The tokenizers kept as downloads of the package manager, which lists them with the programs
type kept struct {
	tokenizers *tokenizers.Tokenizers
}

func Register(host *packages.Packages, tk *tokenizers.Tokenizers) {
	host.Register(kept{tokenizers: tk})
}

func (kept) Packages() []packages.Package { return nil }

func (kept) Extras() []packages.Extra { return nil }

// Each tokenizer kept, its size, checked against the digests it was downloaded with and removed from the programs' list
func (k kept) Keepings(*config.Config) []packages.Keeping {
	var out []packages.Keeping
	for _, held := range k.tokenizers.Kept() {
		about := "The tokenizer of the models of " + held.Title() + ", which counts their tokens exactly."
		if held.Encoding {
			about = "The tiktoken encoding " + held.Title() + " of OpenAI's models, which counts their tokens exactly."
		}
		out = append(out, packages.Keeping{Name: "tokenizer:" + held.Title(), Title: "Tokenizer " + held.Title(), About: about,
			Feature: "Tokenizers", Size: held.Size,
			Check:  func() []string { return k.tokenizers.Problems(held) },
			Remove: func() error { return k.tokenizers.Remove(held) }})
	}
	return out
}
