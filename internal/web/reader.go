package web

import (
	"context"
	"errors"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Registrant that reads pages for every feature of icebath the way the agent's tool that reads pages does: through the website blocklist and
// the checks of private addresses at every redirect, from its cache of pages, a document read as text, each page within the character
// budget of the tool, the whole text of a longer one saved where the agent can read it. A registrant that only reads pages implements
// Backends returning nil
type Reader interface {
	// Pages of the URLs in the order asked, for the session of the profile of the settings, empty for none. An error when the reading
	// failed as a whole, a page that could not be read saying why itself
	Fetch(ctx context.Context, cfg *config.Config, session string, urls []string) ([]*Page, error)
}

// Refusal of a page read where nothing reads pages, such as a build without the agent's web tools
var ErrNoReader = errors.New("Nothing reads web pages in this build of icebath.")

// Pages of the URLs as the first registrant that reads pages reads them, those of the registries nested in this one among them;
// ErrNoReader when none does
func (r *Registry) Fetch(ctx context.Context, cfg *config.Config, session string, urls []string) ([]*Page, error) {
	reader, ok := r.reader()
	if !ok {
		return nil, ErrNoReader
	}
	return reader.Fetch(ctx, cfg, session, urls)
}

// Whether a registrant reads pages
func (r *Registry) Reads() bool {
	_, ok := r.reader()
	return ok
}

// First registrant that reads pages, looked for in nested registries too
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
