package tools

import (
	"cmp"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/schema"
)

// A tool whose schema could not be made valid, so a request sends it as an object of any properties, and why
type Unfitted struct {
	Def Def
	Why string
}

// Tools of the profile whose schema could not be made valid, by name: each is sent as an object of any properties rather than break the
// request it is in
func (t *Tools) Unfit(cfg *config.Config) []Unfitted {
	env := &Env{Config: cfg}
	var out []Unfitted
	for _, def := range t.Of(cfg) {
		if def.Schema == nil || def.Handler == nil {
			continue
		}
		if made := schema.Make(def.For(env)["parameters"]); made.Unfit != "" {
			out = append(out, Unfitted{Def: def, Why: made.Unfit})
		}
	}
	slices.SortFunc(out, func(a, b Unfitted) int { return cmp.Compare(a.Def.Name, b.Def.Name) })
	return out
}
