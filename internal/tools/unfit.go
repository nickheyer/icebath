package tools

import (
	"cmp"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/schema"
)

// Unfitted pairs a tool with an invalid parameter schema and the fallback reason (sent as an open object instead).
type Unfitted struct {
	Def Def
	Why string
}

// Unfit returns tools for cfg's profile that downgraded to open object schemas, sorted by tool name.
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
