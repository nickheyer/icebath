package prompt

import (
	"math"

	"github.com/dlclark/regexp2/v2/syntax"
)

// width returns the maximum match length in runes for expr compiled with IgnoreCase, or -1 if unbounded.
func width(expr string) (int, error) {
	tree, err := syntax.Parse(expr, syntax.ParseOptions{RegexOptions: syntax.IgnoreCase})
	if err != nil {
		return 0, err
	}
	return captureSpans{}.span(tree.Root), nil
}

// captureSpans records maximum match lengths of capturing groups by group number.
type captureSpans map[int]int

// span computes the maximum match length of n, or -1 if unbounded, matching Python getwidth semantics.
func (g captureSpans) span(n *syntax.RegexNode) int {
	switch n.T {
	case syntax.NtOne, syntax.NtNotone, syntax.NtSet:
		return 1
	case syntax.NtMulti:
		return len(n.Str)
	case syntax.NtOneloop, syntax.NtNotoneloop, syntax.NtSetloop, syntax.NtOnelazy, syntax.NtNotonelazy, syntax.NtSetlazy,
		syntax.NtOneloopatomic, syntax.NtNotoneloopatomic, syntax.NtSetloopatomic:
		return times(n.N, 1)
	case syntax.NtLoop, syntax.NtLazyloop:
		return times(n.N, g.span(n.Children[0]))
	case syntax.NtAlternate, syntax.NtBackRefCond:
		return g.widest(n.Children)
	case syntax.NtExprCond:
		// The first child is the condition, which matches zero characters.
		g.span(n.Children[0])
		return g.widest(n.Children[1:])
	case syntax.NtConcatenate:
		sum := 0
		for _, child := range n.Children {
			sum = plus(sum, g.span(child))
		}
		return sum
	case syntax.NtCapture:
		spanned := g.span(n.Children[0])
		g[n.M] = spanned
		return spanned
	case syntax.NtRef:
		if spanned, ok := g[n.M]; ok {
			return spanned
		}
		return -1
	case syntax.NtAtomic, syntax.NtGroup:
		return g.span(n.Children[0])
	case syntax.NtNegLook, syntax.NtPosLook:
		g.span(n.Children[0])
		return 0
	case syntax.NtEmpty, syntax.NtNothing, syntax.NtUpdateBumpalong, syntax.NtBeginning, syntax.NtBol, syntax.NtBoundary,
		syntax.NtECMABoundary, syntax.NtEnd, syntax.NtEndZ, syntax.NtEol, syntax.NtNonboundary, syntax.NtNonECMABoundary, syntax.NtStart:
		return 0
	}
	return -1
}

// widest returns the maximum width across nodes, or -1 if any node is unbounded.
func (g captureSpans) widest(nodes []*syntax.RegexNode) int {
	most := 0
	for _, node := range nodes {
		if n := g.span(node); n < 0 || most < 0 {
			most = -1
		} else {
			most = max(most, n)
		}
	}
	return most
}

// times computes count * each, returning -1 for unbounded counts (marked with math.MaxInt32 by regexp2).
func times(count, each int) int {
	switch {
	case each == 0:
		return 0
	case each < 0, count >= math.MaxInt32, count > (math.MaxInt32-1)/each:
		return -1
	}
	return count * each
}

// plus sums two widths, returning -1 if either is unbounded or exceeds regexp2's maximum.
func plus(a, b int) int {
	if a < 0 || b < 0 || a > math.MaxInt32-1-b {
		return -1
	}
	return a + b
}
