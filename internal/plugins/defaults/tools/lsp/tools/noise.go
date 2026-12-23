package tools

import (
	"slices"
	"sort"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/pyast"
)

// missingAttribute returns the message text that marks a diagnostic with code as a missing attribute, with one code for each Python
// type checker, and whether code is one of them.
func missingAttribute(code string) (string, bool) {
	switch code {
	case "missing-attribute", "attr-defined":
		return "has no attribute", true
	case "reportAttributeAccessIssue":
		return "is unknown", true
	}
	return "", false
}

func isMissingAttribute(d diagnostic) bool {
	marker, ok := missingAttribute(string(d.Code))
	return ok && strings.Contains(string(d.Message), marker)
}

// mixinSelfPositions returns UTF-16-safe positions of self.<attr> inside *Mixin classes (ASCII lines only).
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

// dropMixinSelf filters out missing-attribute diagnostics on self.<attr> inside *Mixin classes.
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
