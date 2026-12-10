// Package shell lexes shell commands without executing them so approval rules see the tokens a shell runs.
package shell

import (
	"errors"
	"unicode/utf8"
	"unsafe"
)

// Detection budget limits and maximum walker recursion depth.
const (
	// Maximum scan steps per detection call (normal scripts use under 10 steps per character).
	MaxScanUnits = 4_000_000
	// Additional scan steps granted per character in the command.
	UnitsPerChar = 16
	// Maximum walker recursion depth per detection call.
	MaxNesting = 1000
)

var (
	// ErrSpent indicates the command exceeded the scan step budget.
	ErrSpent = errors.New("command is too long or complex to scan fully")
	// ErrDeep indicates walker nesting exceeded MaxNesting.
	ErrDeep = errors.New("command nesting exceeds maximum depth")
)

// Lexer scans shell syntax without executing it.
// A zero Lexer is unbounded, while New bounds one detection call and is not safe for concurrent use.
type Lexer struct {
	b *budget
}

// budget tracks remaining scan steps, recursion depth, and memoized results.
type budget struct {
	left  int
	depth int
	// Substitution end offsets keyed by text content and string identity for fast repeat lookups.
	ends  map[string]map[int]int
	known map[textID]map[int]int
	// Memoized Deobfuscate results.
	plain map[string]string
}

// textID identifies a string slice by data pointer and byte length, keeping keys alive so addresses are not reused.
type textID struct {
	data *byte
	n    int
}

// Panic sentinels recovered by Run into ErrSpent and ErrDeep.
type (
	spentPanic struct{}
	deepPanic  struct{}
)

// New returns a Lexer bounded to MaxScanUnits plus UnitsPerChar per rune in command.
func New(command string) Lexer {
	return Lexer{&budget{
		left:  MaxScanUnits + UnitsPerChar*utf8.RuneCountInString(command),
		ends:  map[string]map[int]int{},
		known: map[textID]map[int]int{},
		plain: map[string]string{},
	}}
}

// Run executes fn and converts budget or depth panics into ErrSpent or ErrDeep.
// Budget usage persists across calls, and unrelated panics are re-panicked.
func (l Lexer) Run(fn func()) (err error) {
	if l.b == nil {
		fn()
		return nil
	}
	depth := l.b.depth
	defer func() {
		r := recover()
		switch r.(type) {
		case nil:
			return
		case spentPanic:
			err = ErrSpent
		case deepPanic:
			err = ErrDeep
		default:
			panic(r)
		}
		l.b.depth = depth
	}()
	fn()
	return nil
}

// Enter increments the walker nesting depth and panics with deepPanic past MaxNesting.
func (l Lexer) Enter() {
	if l.b == nil {
		return
	}
	if l.b.depth >= MaxNesting {
		panic(deepPanic{})
	}
	l.b.depth++
}

// Leave decrements the walker nesting depth.
func (l Lexer) Leave() {
	if l.b != nil && l.b.depth > 0 {
		l.b.depth--
	}
}

// spend deducts n units from the scan budget and panics with spentPanic if exhausted.
func (l Lexer) spend(n int) {
	if l.b == nil {
		return
	}
	l.b.left -= n
	if l.b.left < 0 {
		panic(spentPanic{})
	}
}

// endsOf returns the memoized substitution end-offset map for text.
func (b *budget) endsOf(text string) map[int]int {
	id := textID{unsafe.StringData(text), len(text)}
	if ends, ok := b.known[id]; ok {
		return ends
	}
	ends, ok := b.ends[text]
	if !ok {
		ends = map[int]int{}
		b.ends[text] = ends
	}
	b.known[id] = ends
	return ends
}

// memoEnd returns the cached substitution end offset for start in text, computing it with find if absent.
func (l Lexer) memoEnd(text string, start int, find func(string, int) int) int {
	if l.b == nil {
		return find(text, start)
	}
	ends := l.b.endsOf(text)
	end, ok := ends[start]
	if !ok {
		end = find(text, start)
		ends[start] = end
	}
	l.spend(1)
	return end
}
