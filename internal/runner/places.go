package runner

import "github.com/nickheyer/icebath/v2/internal/tools"

// Places runs come from, each source the registrants name with what a person calls it, so the tools host lists every one as a place a
// person may set the tools of
func (r *Runner) Places() []tools.Place {
	var out []tools.Place
	for _, source := range r.Sources() {
		out = append(out, tools.Place{Name: source.Name, Title: source.Title})
	}
	return out
}
