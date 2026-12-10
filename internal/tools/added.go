package tools

import (
	"context"
	"strings"
)

// Adder appends extra text to a tool result after it is finalized and truncated (such as directory instruction files).
// Returns an empty string if there is nothing to add.
type Adder interface {
	Add(ctx context.Context, def Def, call *Call, result string) string
}

// Added returns the combined extra text from all registered Adders (including nested registries) in registration order,
// separated by blank lines.
func (r *Registry) Added(ctx context.Context, def Def, call *Call, result string) string {
	var out strings.Builder
	for _, adder := range r.root().adders(nil) {
		if words := strings.TrimSpace(adder.Add(ctx, def, call, result)); words != "" {
			out.WriteString("\n\n" + words)
		}
	}
	return out.String()
}

// adders collects all Adder registrants from r and its nested registries in registration order.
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
