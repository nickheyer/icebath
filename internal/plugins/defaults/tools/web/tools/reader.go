package tools

import (
	"context"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/web"
)

// screened separates validated URLs into policy/safety failures and safe fetch targets.
func (r *registrant) screened(cfg *config.Config, asked wanted) (fixed map[int]*web.Page, safe []string, positions []int) {
	fixed = asked.invalid
	for i, url := range asked.urls {
		if block := web.Blocked(cfg, url); block != nil {
			fixed[asked.positions[i]] = &web.Page{URL: url, Error: block.Message, Blocked: block}
			continue
		}
		if web.SafeURL(cfg, url) {
			safe = append(safe, url)
			positions = append(positions, asked.positions[i])
		} else {
			fixed[asked.positions[i]] = web.Unread(url, web.BlockedPrivate)
		}
	}
	return fixed, safe, positions
}

// Fetch retrieves and extracts pages for internal callers (such as @url references) using web_extract's validation, caching, and truncation rules.
func (r *registrant) Fetch(ctx context.Context, cfg *config.Config, session string, urls []string) ([]*web.Page, error) {
	items := make([]any, len(urls))
	for i, url := range urls {
		items[i] = url
	}
	asked, blocked := validate(cfg, items)
	if blocked {
		return nil, errors.New("Blocked: URL appears to contain an API key or token. Secrets must not be sent in URLs.")
	}
	call := &tools.Call{SessionID: session, Env: &tools.Env{Config: cfg}}
	fixed, safe, positions := r.screened(cfg, asked)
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
