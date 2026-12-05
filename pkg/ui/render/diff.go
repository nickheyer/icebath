package render

// MaxDiffLines is the line count above which a diff is summarized instead of computed.
const MaxDiffLines = 6000

// Op is a diff line's kind.
type Op int

const (
	Same Op = iota
	Added
	Removed
)

// Line is one diff line with its line numbers before and after the change.
type Line struct {
	Op   Op
	Text string
	Old  int
	New  int
}
