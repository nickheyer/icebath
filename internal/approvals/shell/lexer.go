// Package shell reads shell text as it is written, never running it: quotes, escapes, substitutions, comments, wrappers and carried
// command strings are told apart so the approval rules see the words a shell would run.
package shell

import (
	"errors"
	"unicode/utf8"
	"unsafe"
)

// Work one detection call may spend, and how deep its walkers may nest
const (
	// Steps every detection call may take whatever its length: one per character lexed or handed to a word split. Ordinary scripts cost
	// under ten steps per character, so only the super-linear rescans of a pathological command run the budget out
	MaxScanUnits = 4_000_000
	// Steps each character of the command adds to its budget
	UnitsPerChar = 16
	// Walker recursion levels one detection call may nest, above what a Python reader of the same text reaches before it gives up
	MaxNesting = 1000
)

var (
	// A detection call ran out of its budget before it read the whole command
	ErrSpent = errors.New("The command is too long or complex to read fully.")
	// A walker nested past MaxNesting
	ErrDeep = errors.New("The command nests deeper than icebath reads.")
)

// Shell text read as written, never run. The zero Lexer reads without a bound; New bounds one detection call, and a bounded Lexer is used
// only inside its Run. Not safe for concurrent use
type Lexer struct {
	b *budget
}

// What one detection call may still spend, how deep its walkers sit, and the answers it already paid for
type budget struct {
	left  int
	depth int
	// Substitution ends by text and start: the character at start tells a $( from a backtick. ends holds them by the text's content, as
	// a repeat of an equal text built twice still hits, and known by the text's identity, so a repeat lookup of the same string skips
	// hashing all of it
	ends  map[string]map[int]int
	known map[textID]map[int]int
	// Deobfuscate's answers by word
	plain map[string]string
}

// Identity of a string: where its bytes sit and how many there are. A key holds the bytes alive, so no other text reuses the address
// while the budget lives
type textID struct {
	data *byte
	n    int
}

// Panic values Run turns into ErrSpent and ErrDeep
type (
	spentPanic struct{}
	deepPanic  struct{}
)

// Lexer bounding one detection call on command: MaxScanUnits plus UnitsPerChar for each character of it
func New(command string) Lexer {
	return Lexer{&budget{
		left:  MaxScanUnits + UnitsPerChar*utf8.RuneCountInString(command),
		ends:  map[string]map[int]int{},
		known: map[textID]map[int]int{},
		plain: map[string]string{},
	}}
}

// Runs fn, nil when it finished, ErrSpent when it ran out of the budget and ErrDeep when it nested past MaxNesting. A Run inside another
// on the same Lexer answers for its own fn first, and the budget stays spent for every later step. Any other panic goes on up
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

// One walker nesting level deeper; past MaxNesting the walk ends and Run answers ErrDeep
func (l Lexer) Enter() {
	if l.b == nil {
		return
	}
	if l.b.depth >= MaxNesting {
		panic(deepPanic{})
	}
	l.b.depth++
}

// One walker nesting level back out
func (l Lexer) Leave() {
	if l.b != nil && l.b.depth > 0 {
		l.b.depth--
	}
}

// Takes n steps off the budget, ending the walk once it is spent
func (l Lexer) spend(n int) {
	if l.b == nil {
		return
	}
	l.b.left -= n
	if l.b.left < 0 {
		panic(spentPanic{})
	}
}

// The substitution ends already found in text, found once by its content and kept by its identity after that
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

// Answer of find for the substitution at start of text, remembered for the detection call: a fresh answer costs the steps find takes, and
// every call, fresh or repeat, one more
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
