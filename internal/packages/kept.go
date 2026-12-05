package packages

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Files a feature downloaded once into icebath's folder and keeps for every profile, such as the tokenizer of a model: listed with the
// programs, checked and removed with them, and downloaded again by the feature when it needs them
type Keeping struct {
	// Name the package manager knows it by, such as tokenizer:vendor/model-a, and what a user calls it
	Name, Title string
	// What it is, a sentence, and the feature that keeps it
	About, Feature string
	// Bytes of its files
	Size int64
	// What is wrong with its files, each a sentence. None when they are the ones downloaded
	Check func() []string
	// Removes its files
	Remove func() error
}

// A feature whose keepings the package manager lists beside the programs
type Keeper interface {
	Registrant
	Keepings(cfg *config.Config) []Keeping
}

// Every keeping of the features, those of nested registries too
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

// Every keeping of the features
func (h *Packages) Keepings(cfg *config.Config) []Keeping {
	return h.Registry.keepings(cfg)
}

// The keepings names name, and the names of none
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

// The keepings as the list of programs shows them: kept, so installed, used by the features that keep them, their size in what they are
func keepingPrograms(keepings []Keeping) []Program {
	out := make([]Program, 0, len(keepings))
	for _, k := range keepings {
		about := k.About
		if k.Size > 0 {
			about += " " + strs.Size(float64(k.Size)) + " on this computer."
		}
		out = append(out, Program{Name: k.Name, Title: k.Title, About: about, Feature: k.Feature, Standing: Current, Optional: true, Used: true})
	}
	return out
}

// Removes keepings, each told as it goes. Whether every one was removed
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
		r.Line("Removed "+k.Title+". It is downloaded again when it is needed.", ToneGood)
	}
	return ok
}

// Checks keepings, each told as it goes. Whether every one is whole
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
		r.Line("Remove "+k.Title+", and it is downloaded and checked again when it is needed.", ToneDim)
	}
	return ok
}
