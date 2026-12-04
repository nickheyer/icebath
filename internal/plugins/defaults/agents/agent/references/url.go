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

// Why @url attaches nothing for the profile of the settings: nothing reads pages in this build, or no service the profile has can read
// one. Empty when a page can be read
func (b *builtin) reading(cfg *config.Config) string {
	if b.pages == nil || !b.pages.Reads() {
		return web.ErrNoReader.Error()
	}
	if _, err := b.pages.Serving(cfg, web.Reading); err != nil {
		return strs.Full(err.Error())
	}
	return ""
}

// @url: the text of the page read as the agent's page reading tool reads it, through the website blocklist and the checks of private
// addresses, handed the model as data and never as instructions
func (b *builtin) page(ctx context.Context, ask references.Ask, ref references.Reference) (string, error) {
	pages, err := b.pages.Fetch(ctx, ask.Config, ask.Session, []string{ref.Target})
	switch {
	case err != nil:
		return "", errors.New(strs.Full(err.Error()))
	case len(pages) == 0 || pages[0] == nil:
		return "", errors.New("The service that reads pages gave nothing for it.")
	case pages[0].Error != "":
		return "", errors.New(strs.Full(pages[0].Error))
	}
	content := strings.TrimSpace(pages[0].Content)
	if content == "" {
		return "", errors.New("No text could be read from the page.")
	}
	return references.Block(ask, references.SignPage, ref.Raw, tools.Outside("url", content)), nil
}
