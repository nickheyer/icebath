package hooks

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// A place a point is fired from: the point, the feature whose moment it is, and that moment, as a person reads them
type Site struct {
	Point string
	// Feature that fires it, such as the chat apps or the task board
	By string
	// When it fires, such as "as a message of a chat app arrives, before who wrote it is let in"
	When string
}

// Registrant of a feature that fires points: the moments of its own it tells the hooks of, which the hooks screen and Doctor read, so a
// hook set on a point nothing in this build fires is said never to run
type Firer interface {
	Fires() []Site
}

// The moments a feature fires points at, as a registrant of their own that sets no callback
type Sites []Site

func (Sites) Hooks(*config.Config) []Hook { return nil }

func (s Sites) Fires() []Site { return s }

// Every place a point is fired from, as the registrants that fire points say, those of nested registries in their place
func (r *Registry) Sites() []Site {
	var out []Site
	for _, registrant := range r.registrants {
		switch found := registrant.(type) {
		case *Registry:
			out = append(out, found.Sites()...)
		case Firer:
			out = append(out, found.Fires()...)
		}
	}
	return out
}

// Places the point is fired from in this build, none for a point nothing here fires, so a hook set on it never runs
func (h *Hooks) Fired(point string) []Site {
	if h == nil {
		return nil
	}
	return slices.DeleteFunc(h.Registry.Sites(), func(site Site) bool { return site.Point != point })
}
