package references

import (
	"context"
	"errors"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/references"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Reports why @url is unavailable for cfg, or empty if page reading is configured.
func (b *builtin) reading(cfg *config.Config) string {
	if b.pages == nil || !b.pages.Reads() {
		return web.ErrNoReader.Error()
	}
	if _, err := b.pages.Serving(cfg, web.Reading); err != nil {
		return strs.Full(err.Error())
	}
	return ""
}

// Expands @url: using the web reader with blocklist and private-IP checks, wrapped as untrusted data.
func (b *builtin) page(ctx context.Context, ask references.Ask, ref references.Reference) (string, error) {
	if b.pages == nil {
		return "", errors.New(strs.Full(web.ErrNoReader.Error()))
	}
	pages, err := b.pages.Fetch(ctx, ask.Config, ask.Session, []string{ref.Target})
	switch {
	case err != nil:
		return "", errors.New(strs.Full(err.Error()))
	case len(pages) == 0 || pages[0] == nil:
		return "", errors.New("Page reader returned no result.")
	case pages[0].Error != "":
		return "", errors.New(strs.Full(pages[0].Error))
	}
	content := strings.TrimSpace(pages[0].Content)
	if content == "" {
		return "", errors.New("No text could be extracted from the page.")
	}
	return references.Block(ask, references.SignPage, ref.Raw, tools.Outside("url", content)), nil
}
