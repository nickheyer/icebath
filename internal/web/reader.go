package web

import (
	"context"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Reader extracts page content using the web tool's blocklist, redirect checks, cache, and character budget.
// A registrant that only reads pages implements Backends returning nil.
type Reader interface {
	// Fetch retrieves pages for urls in order, returning an error only if the entire batch fails.
	Fetch(ctx context.Context, cfg *config.Config, session string, urls []string) ([]*Page, error)
}

// ErrNoReader is returned when no registered backend implements Reader.
var ErrNoReader = errors.New("Web page extraction is not available in this build of icebath.")

// Fetch delegates page extraction to the first registered Reader, searching nested registries.
func (r *Registry) Fetch(ctx context.Context, cfg *config.Config, session string, urls []string) ([]*Page, error) {
	reader, ok := r.reader()
	if !ok {
		return nil, ErrNoReader
	}
	return reader.Fetch(ctx, cfg, session, urls)
}

// Reads reports whether any registered backend implements Reader.
func (r *Registry) Reads() bool {
	_, ok := r.reader()
	return ok
}

// reader returns the first registered Reader, searching nested registries.
func (r *Registry) reader() (Reader, bool) {
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			if reader, ok := nested.reader(); ok {
				return reader, true
			}
			continue
		}
		if reader, ok := registrant.(Reader); ok {
			return reader, true
		}
	}
	return nil, false
}
