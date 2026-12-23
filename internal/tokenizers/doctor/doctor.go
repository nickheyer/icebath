package doctor

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/tokenizers"
	tokenizersconfig "github.com/lotekrelay/icebath/v2/internal/tokenizers/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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

// files verifies cached tokenizer files against their recorded checksums and removes corrupted caches on repair.
func (c checks) files(_ context.Context, _ *config.Config) ([]doctor.Finding, error) {
	kept := c.tokenizers.Kept()
	var out []doctor.Finding
	for _, k := range kept {
		problems := c.tokenizers.Problems(k)
		if len(problems) == 0 {
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: k.Title() + " tokenizer files failed verification",
			Detail: strings.Join(problems, " "), Fix: "Remove the corrupted files so they are re-downloaded on next use. Token counts " +
				"are estimated in the meantime.", Key: "files:" + k.Title(),
			Repair: func(context.Context) (string, error) {
				if err := c.tokenizers.Remove(k); err != nil {
					return "", err
				}
				return "Removed cached files for " + k.Title() + ". They will be re-downloaded on next use.", nil
			}})
	}
	if len(out) > 0 || len(kept) == 0 {
		return out, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Cached tokenizers match their download checksums",
		Detail: strs.Count(len(kept), "tokenizer") + ", " + strs.Size(float64(c.tokenizers.Size()))}}, nil
}

// fetch checks whether tokenizer download prompts are enabled.
func fetch(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if cfg.GetBool(tokenizersconfig.Fetch) {
		return nil, nil
	}
	return []doctor.Finding{{Status: doctor.Note, Text: "Tokenizer downloads are disabled",
		Fix: "Enable Offer downloads under Tokenizers in /settings for exact counts. Uncached models estimate tokens from text length."}}, nil
}
