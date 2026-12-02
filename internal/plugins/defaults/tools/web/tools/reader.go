package tools

import (
	"context"
	"errors"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/web"
)

// Pages read for a feature other than the tool, such as an @url of a message, the way a call of web_extract reads them: an address that
// carries what looks like a secret refused, one of a private host left unread, the rest read by the service that reads pages from the page
// cache, a document read as text, and each page cut to the character budget of the settings with its whole text saved aside
func (r *registrant) Fetch(ctx context.Context, cfg *config.Config, session string, urls []string) ([]*web.Page, error) {
	items := make([]any, len(urls))
	for i, url := range urls {
		items[i] = url
	}
	asked, blocked := validate(items)
	if blocked {
		return nil, errors.New("The address carries what looks like an API key or a token, and secrets are never sent in an address.")
	}
	call := &tools.Call{SessionID: session, Env: &tools.Env{Config: cfg}}
	fixed := asked.invalid
	var safe []string
	var positions []int
	for i, url := range asked.urls {
		if web.SafeURL(cfg, url) {
			safe = append(safe, url)
			positions = append(positions, asked.positions[i])
		} else {
			fixed[asked.positions[i]] = web.Unread(url, web.BlockedPrivate)
		}
	}
	var pages []*web.Page
	if len(safe) > 0 {
		backend, err := r.backends.Serving(cfg, web.Reading)
		if err != nil {
			return nil, err
		}
		if pages, err = r.pages(ctx, call, backend, safe, "markdown"); err != nil {
			return nil, err
		}
	}
	if len(fixed) > 0 {
		pages = merge(len(items), fixed, positions, safe, pages)
	}
	r.truncate(cfg, pages, r.charLimit(cfg, nil), map[string]any{"pages_truncated": 0, "truncation_metrics": []any{}})
	return pages, nil
}
