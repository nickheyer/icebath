package prompt

import (
	"math"

	"github.com/dlclark/regexp2/v2/syntax"
)

// Most characters a match of the expression, compiled IgnoreCase, can span, or -1 when nothing bounds it. Lookarounds and anchors span
// nothing, as Python's getwidth counts them, and a backreference spans what its group spans, as getwidth takes it from the group
func width(expr string) (int, error) {
	tree, err := syntax.Parse(expr, syntax.ParseOptions{RegexOptions: syntax.IgnoreCase})
	if err != nil {
		return 0, err
	}
	return captureSpans{}.span(tree.Root), nil
}

// Spans of the capturing groups read so far, by number, which a backreference to one of them spans. Every group is read, also one
// inside a lookaround or after a part nothing bounds, as Python records each group's width where the group closes
type captureSpans map[int]int

// Most characters a match of the node can span, or -1 when nothing bounds it: the rules of regexp2's own maximum length, which it keeps
// unexported, with groups read through, an unbounded repeat of something that spans nothing spanning nothing, and a backreference
// spanning the group it names, as in Python. A backreference to a group not read before it is unbounded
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
		// The first child is the condition, which spans nothing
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

// Span of the widest of the nodes, -1 when any of them is unbounded. Each node is read, so the groups of every one are known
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

// Span of count repeats of something that spans each, -1 for an unbounded count or one past what regexp2 counts. regexp2 marks an
// unbounded count with math.MaxInt32
func times(count, each int) int {
	switch {
	case each == 0:
		return 0
	case each < 0, count >= math.MaxInt32, count > (math.MaxInt32-1)/each:
		return -1
	}
	return count * each
}

// Span of two spans one after the other, -1 when either is unbounded or the sum is past what regexp2 counts
func plus(a, b int) int {
	if a < 0 || b < 0 || a > math.MaxInt32-1-b {
		return -1
	}
	return a + b
}
