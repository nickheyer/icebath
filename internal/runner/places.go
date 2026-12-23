package runner

import "github.com/lotekrelay/icebath/v2/internal/tools"

// Places returns all registered run sources as tool places.
func (r *Runner) Places() []tools.Place {
	var out []tools.Place
	for _, source := range r.Sources() {
		out = append(out, tools.Place{Name: source.Name, Title: source.Title})
	}
	return out
}
