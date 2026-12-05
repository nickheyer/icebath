package doctor

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
	tokenizersconfig "github.com/nickheyer/icebath/v2/internal/tokenizers/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	tokenizers *tokenizers.Tokenizers
}

func Register(host *doctor.Doctor, tk *tokenizers.Tokenizers) {
	host.Register(checks{tokenizers: tk})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "tokenizers.files", Title: "Tokenizers", Area: doctor.AreaModels, Order: 60, Run: c.files},
		{Name: "tokenizers.fetch", Title: "Downloading tokenizers", Area: doctor.AreaModels, Order: 61, Run: fetch},
	}
}

// Each tokenizer kept whose files are not the ones that were downloaded and checked against the digests their publishers give, removed
// on repair so the next count downloads them again
func (c checks) files(_ context.Context, _ *config.Config) ([]doctor.Finding, error) {
	kept := c.tokenizers.Kept()
	var out []doctor.Finding
	for _, k := range kept {
		problems := c.tokenizers.Problems(k)
		if len(problems) == 0 {
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The " + k.Title() + " tokenizer files do not match the download",
			Detail: strings.Join(problems, " "), Fix: "Remove them, and they are downloaded and checked again the next time a model counts " +
				"with this tokenizer. Until then its tokens are estimated.", Key: "files:" + k.Title(),
			Repair: func(context.Context) (string, error) {
				if err := c.tokenizers.Remove(k); err != nil {
					return "", err
				}
				return "Removed the files for " + k.Title() + ". They are downloaded again the next time a model counts tokens with this " +
					"tokenizer.", nil
			}})
	}
	if len(out) > 0 || len(kept) == 0 {
		return out, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "The tokenizers kept are the files that were downloaded",
		Detail: strs.Count(len(kept), "tokenizer") + ", " + strs.Size(float64(c.tokenizers.Size()))}}, nil
}

// Whether a session offers to download a tokenizer a model needs, without which a model whose tokenizer is not here has its tokens estimated
func fetch(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if cfg.GetBool(tokenizersconfig.Fetch) {
		return nil, nil
	}
	return []doctor.Finding{{Status: doctor.Note, Text: "Tokenizer downloads are not offered",
		Fix: "Turn Offer downloads on under Tokenizers in /settings to count every model's tokens exactly. Until then a model " +
			"whose tokenizer is not on this computer has its tokens estimated."}}, nil
}
