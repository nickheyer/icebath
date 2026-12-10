package tools

import (
	"slices"
	"sort"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/pyast"
)

// Text the message of a missing attribute finding holds, by the rule code each checker gives it: ty, then pyright and basedpyright, whose
// code also covers real errors worded otherwise, then mypy and zuban
var missingAttribute = map[string]string{"missing-attribute": "has no attribute", "reportAttributeAccessIssue": "is unknown",
	"attr-defined": "has no attribute"}

func isMissingAttribute(d diagnostic) bool {
	marker, ok := missingAttribute[string(d.Code)]
	return ok && strings.Contains(string(d.Message), marker)
}

// Places of every self.<attr> whose nearest enclosing class is named *Mixin: where self starts, which ty reports, and where the attribute
// name starts, which pyright reports. Only places on lines of ASCII alone count, as the syntax tree counts bytes and a server UTF-16
// units. None when the source does not parse
func mixinSelfPositions(src string) map[position]bool {
	out := map[position]bool{}
	tree, err := pyast.Parse(src)
	if err != nil {
		return out
	}
	starts := []int{0}
	for i := 0; i < len(src); i++ {
		switch src[i] {
		case '\n':
			starts = append(starts, i+1)
		case '\r':
			if i+1 < len(src) && src[i+1] == '\n' {
				i++
			}
			starts = append(starts, i+1)
		}
	}
	add := func(offset int) {
		line := sort.Search(len(starts), func(i int) bool { return starts[i] > offset }) - 1
		end := len(src)
		if line+1 < len(starts) {
			end = starts[line+1]
		}
		for i := starts[line]; i < end; i++ {
			if src[i] >= 0x80 {
				return
			}
		}
		out[position{Line: line, Character: offset - starts[line]}] = true
	}
	type frame struct {
		node  *pyast.Node
		class string
	}
	stack := []frame{{tree, ""}}
	for len(stack) > 0 {
		f := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		n := f.node
		if n.Kind == pyast.Attribute && strings.HasSuffix(f.class, "Mixin") {
			if value := n.Child("value"); value != nil && value.Kind == pyast.NameExpr && value.Ident == "self" {
				add(n.Start)
				add(n.End - len(n.Ident))
			}
		}
		class := f.class
		if n.Kind == pyast.ClassDef {
			class = n.Ident
		}
		for _, field := range n.Fields {
			for _, child := range field {
				if child != nil {
					stack = append(stack, frame{child, class})
				}
			}
		}
	}
	return out
}

// The diagnostics of a Python file without the missing attribute findings on a self.<attr> a *Mixin class owns, which a checker reading
// the mixin alone reports though the class it is mixed into defines the attribute. Every other finding, and every one whose place or kind
// is uncertain, is kept in its order
func dropMixinSelf(path string, text *string, diags []diagnostic) []diagnostic {
	if len(diags) == 0 || text == nil || !strings.HasSuffix(path, ".py") && !strings.HasSuffix(path, ".pyi") {
		return diags
	}
	if !slices.ContainsFunc(diags, isMissingAttribute) {
		return diags
	}
	positions := mixinSelfPositions(*text)
	kept := make([]diagnostic, 0, len(diags))
	for _, d := range diags {
		if !isMissingAttribute(d) || !positions[d.Range.Start] {
			kept = append(kept, d)
		}
	}
	return kept
}
