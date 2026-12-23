package hooks

import (
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Site describes where a hook point fires for display in status and diagnostics.
type Site struct {
	Point string
	// Feature or subsystem firing the hook point.
	By string
	// Human-readable description of when the point fires.
	When string
}

// Firer reports hook sites triggered by a registrant so diagnostics can warn on configured hooks that never fire.
type Firer interface {
	Fires() []Site
}

// Sites is a standalone Firer registrant that declares firing sites without registering callbacks.
type Sites []Site

func (Sites) Hooks(*config.Config) []Hook { return nil }

func (s Sites) Fires() []Site { return s }

// Sites returns all declared hook firing sites across registered Firers and nested registries.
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

// Fired returns all declared firing sites for the given hook point, or nil if nothing fires it.
func (h *Hooks) Fired(point string) []Site {
	if h == nil {
		return nil
	}
	return slices.DeleteFunc(h.Registry.Sites(), func(site Site) bool { return site.Point != point })
}
