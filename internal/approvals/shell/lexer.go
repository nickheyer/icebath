// Package shell lexes shell commands without executing them so approval rules see the tokens a shell runs.
package shell

import (
	"errors"
	"fmt"
	"runtime/debug"
	"strconv"
	"strings"
	"unicode/utf8"
	"unsafe"

	"github.com/rs/zerolog/log"
)

// Detection budget limits and maximum walker recursion depth.
const (
	// Maximum scan steps per detection call (normal scripts use under 10 steps per character).
	MaxScanUnits = 4_000_000
	// Additional scan steps granted per character in the command, enough for the reader to follow every program a long benign
	// command runs (its strings, standard input and run-time words) through each nesting level.
	UnitsPerChar = 24
	// Maximum walker recursion depth per detection call.
	MaxNesting = 1000
	// Maximum candidate programs inspected per detection call (command strings, here-documents, resolved words, decoded payloads).
	// Exceeding this cap marks the scan incomplete.
	MaxCandidates = 4096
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
	// Shell state the command starts with from the session's earlier commands, or nil
	c *Carried
}

// budget tracks remaining scan steps, recursion depth, memoized results, and what the scan could not read.
type budget struct {
	left  int
	depth int
	// Substitution end offsets keyed by text content and string identity for fast repeat lookups.
	ends  map[string]map[int]int
	known map[textID]map[int]int
	// Memoized Deobfuscate results.
	plain map[string]string
	// Words results memoized by text identity and start offset.
	words map[wordsAt]wordsRead
	// Memoized shell and wrapper readings keyed by program name and arguments.
	calls map[string][]Call
	runs  map[string][]Run
	// Cached per-text analysis results keyed by query name and text.
	memo map[memoKey]any
	// Candidate programs read so far, bounded by MaxCandidates.
	candidates int
	// First construct the scan could not read, or "" when it read everything it met.
	unread string
	// First unread program already covered by a dedicated finding (such as a piped download), or ""
	covered string
	// Whether the commands the carried state runs and makes programs run have been added to a resolved reading
	carriedRead bool
}

// memoKey identifies a cached analysis result by query kind and source text.
type memoKey struct {
	kind, text string
}

// wordsAt identifies one Words call: the text by identity and the start offset.
type wordsAt struct {
	text  textID
	start int
}

// wordsRead is one memoized Words result.
type wordsRead struct {
	words []Word
	ok    bool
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
	return NewIn(command, nil)
}

// NewIn returns a Lexer for command starting with optional carried shell state (nil when fresh), budgeted to MaxScanUnits plus UnitsPerChar
// per rune across both command and state. Carried variables, aliases, and functions apply before the line starts, while non-definition
// statements mark the scan incomplete and are inspected as pre-command code.
func NewIn(command string, carried *Carried) Lexer {
	l := Lexer{&budget{
		left:  MaxScanUnits + UnitsPerChar*(utf8.RuneCountInString(command)+carried.size()),
		ends:  map[string]map[int]int{},
		known: map[textID]map[int]int{},
		plain: map[string]string{},
		words: map[wordsAt]wordsRead{},
		calls: map[string][]Call{},
		runs:  map[string][]Run{},
		memo:  map[memoKey]any{},
	}, carried}
	if carried != nil && carried.Statements != "" {
		l.Unread(unreadCarried)
	}
	return l
}

// In returns a Lexer reusing l's budget for commands starting with optional carried shell state (nil when fresh).
func (l Lexer) In(carried *Carried) Lexer {
	l.c = carried
	return l
}

// Carried returns the shell state the commands l reads start in, or nil.
func (l Lexer) Carried() *Carried {
	return l.c
}

// Memo returns what compute reads from text under kind, read once per detection call: every later call is charged one unit and given
// the first result. A zero Lexer computes every time.
func (l Lexer) Memo(kind, text string, compute func() any) any {
	if l.b == nil {
		return compute()
	}
	key := memoKey{kind, text}
	if value, ok := l.b.memo[key]; ok {
		l.spend(1)
		return value
	}
	value := compute()
	l.b.memo[key] = value
	return value
}

// Unread records that the scan met a construct it cannot read (a program taken from standard input it cannot see, a command word only
// known at run time, a bound it reached), so the command counts as too complex to scan fully. The first reason is kept. A zero Lexer
// records nothing.
func (l Lexer) Unread(reason string) {
	if l.b != nil && l.b.unread == "" {
		l.b.unread = reason
	}
}

// Incomplete returns the first construct the scan could not read, or "" when it read everything it met.
func (l Lexer) Incomplete() string {
	if l.b == nil {
		return ""
	}
	return l.b.unread
}

// Covered records an unanalyzable program that is already covered by a dedicated finding (such as a downloaded script piped to a shell),
// avoiding a generic scan-incomplete flag while still exposing the reason through Unseen to fail-closed guards. Keeps only the first
// reason and is a no-op on a zero Lexer.
func (l Lexer) Covered(reason string) {
	if l.b != nil && l.b.covered == "" {
		l.b.covered = reason
	}
}

// Unseen returns the first program the scan could not read, whether or not a finding stands for it, or "" when it read every program
// the command runs.
func (l Lexer) Unseen() string {
	if l.b == nil {
		return ""
	}
	if l.b.unread != "" {
		return l.b.unread
	}
	return l.b.covered
}

// Charge deducts n units of reading work from the budget and panics with spentPanic if exhausted, which Run turns into ErrSpent.
func (l Lexer) Charge(n int) {
	l.spend(n)
}

// Candidate counts one more candidate program the scan reads and reports whether it is within MaxCandidates. Past the bound the scan is
// marked incomplete and the caller drops the candidate.
func (l Lexer) Candidate() bool {
	if l.b == nil {
		return true
	}
	l.spend(1)
	if l.b.candidates >= MaxCandidates {
		l.Unread("too many candidate programs in one command to analyze")
		return false
	}
	l.b.candidates++
	return true
}

// readingKey encodes a program name and its arguments as one map key, each part prefixed by its length so no two lists share a key.
func readingKey(name string, args []string) string {
	var b strings.Builder
	b.WriteString(strconv.Itoa(len(name)))
	b.WriteByte(':')
	b.WriteString(name)
	for _, arg := range args {
		b.WriteString(strconv.Itoa(len(arg)))
		b.WriteByte(':')
		b.WriteString(arg)
	}
	return b.String()
}

// unreadFault is what a scan could not read when the reader itself failed on the command.
const unreadFault = "a command construct that could not be parsed"

// Run executes fn and converts budget or depth panics into ErrSpent or ErrDeep while retaining budget usage across calls. Any unexpected
// panic is logged with a stack trace, marks the scan incomplete, and returns ErrSpent so the command fails closed for interactive approval
// instead of passing uninspected or crashing the process. A zero Lexer lets unexpected panics propagate.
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
			log.Error().Str("panic", fmt.Sprint(r)).Bytes("stack", debug.Stack()).
				Msg("approvals: command parser failed, treating command as too complex to inspect")
			l.Unread(unreadFault)
			err = ErrSpent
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
