package tools

import (
	"context"
	"strings"
)

// Registrant that adds words of its own to what the model reads of a call's result, such as the instruction files of a folder the call
// first reached: asked once the result is whole and anything too long of it saved aside, so its words are never cut off with the result;
// empty for nothing to add
type Adder interface {
	Add(ctx context.Context, def Def, call *Call, result string) string
}

// Words every registrant of the host that adds to results gives for the call, those of the registries nested in it among them, in the
// order they were registered, each after a blank line; empty for none
func (r *Registry) Added(ctx context.Context, def Def, call *Call, result string) string {
	var out strings.Builder
	for _, adder := range r.root().adders(nil) {
		if words := strings.TrimSpace(adder.Add(ctx, def, call, result)); words != "" {
			out.WriteString("\n\n" + words)
		}
	}
	return out.String()
}

// Registrants that add to results, those of the registries nested in this one in their place
func (r *Registry) adders(into []Adder) []Adder {
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			into = nested.adders(into)
			continue
		}
		if adder, ok := registrant.(Adder); ok {
			into = append(into, adder)
		}
	}
	return into
}
