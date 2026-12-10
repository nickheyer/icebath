package packages

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Keeping represents feature-managed files stored under icebath's directory and listed alongside programs.
type Keeping struct {
	// Identifier (such as tokenizer:vendor/model-a) and display title.
	Name, Title string
	// Description and owning feature name.
	About, Feature string
	// Total size in bytes.
	Size int64
	// Integrity check returning diagnostic error strings, or nil if valid.
	Check func() []string
	// Deletes the stored files.
	Remove func() error
}

// Keeper is implemented by features that expose Keeping entries in /programs.
type Keeper interface {
	Registrant
	Keepings(cfg *config.Config) []Keeping
}

// keepings collects Keeping entries from r and all nested registries.
func (r *Registry) keepings(cfg *config.Config) []Keeping {
	var out []Keeping
	for _, registrant := range r.registrants {
		switch got := registrant.(type) {
		case *Registry:
			out = append(out, got.keepings(cfg)...)
		case Keeper:
			out = append(out, got.Keepings(cfg)...)
		}
	}
	return out
}

// Keepings returns all Keeping entries registered across features.
func (h *Packages) Keepings(cfg *config.Config) []Keeping {
	return h.Registry.keepings(cfg)
}

// keepingsIn partitions names into matching Keeping entries and remaining names.
func (h *Packages) keepingsIn(cfg *config.Config, names []string) ([]Keeping, []string) {
	if len(names) == 0 {
		return nil, names
	}
	all := h.Keepings(cfg)
	var found []Keeping
	var rest []string
	for _, name := range names {
		if i := slices.IndexFunc(all, func(k Keeping) bool { return k.Name == name }); i >= 0 {
			found = append(found, all[i])
			continue
		}
		rest = append(rest, name)
	}
	return found, rest
}

// keepingPrograms converts Keeping entries into Program items for listing.
func keepingPrograms(keepings []Keeping) []Program {
	out := make([]Program, 0, len(keepings))
	for _, k := range keepings {
		about := k.About
		if k.Size > 0 {
			about += " (" + strs.Size(float64(k.Size)) + " on disk)."
		}
		out = append(out, Program{Name: k.Name, Title: k.Title, About: about, Feature: k.Feature, Standing: Current, Optional: true, Used: true})
	}
	return out
}

// removeKeepings deletes each keeping and reports the outcome.
func removeKeepings(keepings []Keeping, r Reporter) bool {
	ok := true
	for _, k := range keepings {
		if k.Remove == nil {
			continue
		}
		if err := k.Remove(); err != nil {
			r.Line(err.Error(), ToneBad)
			ok = false
			continue
		}
		r.Line("Removed "+k.Title+". It will be re-downloaded when needed.", ToneGood)
	}
	return ok
}

// checkKeepings verifies each keeping and reports any integrity problems.
func checkKeepings(keepings []Keeping, r Reporter) bool {
	ok := true
	for _, k := range keepings {
		var problems []string
		if k.Check != nil {
			problems = k.Check()
		}
		if len(problems) == 0 {
			r.Line(k.Title+" is intact.", ToneGood)
			continue
		}
		ok = false
		for _, problem := range problems {
			r.Line(k.Title+": "+problem, ToneBad)
		}
		r.Line("Remove "+k.Title+" to re-download and verify it when needed.", ToneDim)
	}
	return ok
}
