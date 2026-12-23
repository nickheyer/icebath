package memory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Built-in memory target identifiers.
const (
	Notes = "memory"
	User  = "user"
)

// Targets returns the built-in memory targets in display order.
func Targets() []string {
	return []string{User, Notes}
}

// Title returns the user-facing title for target.
func Title(target string) string {
	if target == User {
		return "About you"
	}
	return "Notes"
}

// About returns a short user-facing description for target.
func About(target string) string {
	if target == User {
		return "Agent notes on who you are and how you work"
	}
	return "Agent notes on your setup, tools, and lessons learned"
}

// Heading returns the system prompt section heading for target.
func Heading(target string) string {
	if target == User {
		return "About the user"
	}
	return "Your notes"
}

// Delimiter separates entries stored in a memory markdown file.
const Delimiter = "\n§\n"

// Operation action names for Store mutations.
const (
	OpAdd    = "add"
	OpPatch  = "patch"
	OpRemove = "remove"
)

// lockWait caps how long a write waits for another process holding the file lock.
const lockWait = 10 * time.Second

// Problem identifies why a Store mutation failed, or Fine on success.
type Problem int

const (
	Fine Problem = iota
	// Unreadable indicates the target file exists but could not be read or decoded as UTF-8.
	Unreadable
	// Invalid indicates a malformed operation (e.g., unknown action or missing text), with Detail identifying the field.
	Invalid
	// Flagged indicates content matched a strict prompt-injection rule, with Detail reporting the matched pattern.
	Flagged
	// Full indicates the change would exceed the character limit, with Used storing the resulting size.
	Full
	// NoMatch indicates Old matched no entry. Closest holds near matches.
	NoMatch
	// Ambiguous indicates Old matched multiple distinct entries. Matches lists them.
	Ambiguous
	// Repeated indicates Old appeared multiple times within the matched entry. Count gives the occurrence count.
	Repeated
	// Unchanged indicates a patch produced no change to the entry.
	Unchanged
	// Stale indicates a pinned entry changed on disk since the operation was staged or read.
	Stale
	// Emptying indicates a batch would remove all remaining entries (only a single removal of the last entry is allowed).
	Emptying
)

// Patched records the before and after text of a patched entry.
type Patched struct {
	Before, After string
}

// Result describes the outcome and details of a Store operation batch.
type Result struct {
	Problem Problem
	// At is the 1-based operation index for per-op failures, or 0 for batch-wide failures.
	At     int
	Action string
	// Old is the unmatched text and Detail specifies the invalid field or matched threat pattern.
	Old, Detail string
	// Count is the number of matches found when Problem is Repeated.
	Count int
	// Entries, Closest, and Matches report current entries, fuzzy suggestions, and ambiguous matches.
	Entries, Closest, Matches []string
	// Used and Limit track character usage against the target limit.
	Used, Limit int
	// Picked records the full entry selected by each destructive operation.
	Picked []string
	// Applied additions, patches, and removals.
	Added   []string
	Patches []Patched
	Removed []string
	// Duplicate is true when adding an entry that already exists made no change.
	Duplicate bool
}

// OK reports whether the operation succeeded.
func (r Result) OK() bool { return r.Problem == Fine }

// Consolidating reports whether the error is recoverable by retrying (such as freeing space or disambiguating).
func (r Result) Consolidating() bool {
	return !r.OK() && r.Problem != Unreadable && r.Problem != Flagged
}

// Shown returns a single-sentence user-facing failure reason starting with "Not saved", or "" on success.
func (r Result) Shown() string {
	var why string
	switch r.Problem {
	case Fine:
		return ""
	case Unreadable:
		why = "the file could not be read."
	case Flagged:
		why = "the text looks like it could steer the agent."
	case Full:
		why = "it would use " + strs.Thousands(r.Used) + " of " + strs.Thousands(r.Limit) + " characters, so the agent must make room first."
	case Emptying:
		why = "it would empty the file."
	case Stale:
		why = "the target entry changed since it was read."
	case Invalid:
		why = "the change was incomplete."
	default:
		why = "the target entry was not found as written."
	}
	return "Not saved because " + why
}

// Op describes a single add, patch, or remove operation on a memory target.
type Op struct {
	Action  string `json:"action"`
	Content string `json:"content,omitempty"`
	Old     string `json:"old_text,omitempty"`
	// Pinned locks a staged edit, or one a person asked for, to a specific full entry.
	Pinned string `json:"pinned,omitempty"`
}

// Destructive reports whether the operation modifies or deletes an existing entry.
func (o Op) Destructive() bool { return o.Action == OpPatch || o.Action == OpRemove }

// Change returns the entry text before and after applying the operation.
func (o Op) Change() (before, after string) {
	switch o.Action {
	case OpAdd:
		return "", strings.TrimSpace(o.Content)
	case OpRemove:
		return o.Pinned, ""
	}
	return o.Pinned, strings.TrimSpace(strings.Replace(o.Pinned, o.Old, o.Content, 1))
}

// Store manages a profile's MEMORY.md and USER.md files under per-file advisory locks.
type Store struct {
	Dir                    string
	MemoryLimit, UserLimit int
	MemoryOn, UserOn       bool
	// PendingExpiry configures how long unreviewed staged writes remain queued (0 disables expiration).
	PendingExpiry time.Duration
	scans         *prompt.Scanner
}

// StoreOf builds a Store configured for cfg's profile using the base threat scanner; callers with a Memory host or Registry call its
// StoreOf so declared variable names are screened.
func StoreOf(cfg *config.Config) *Store {
	return storeOf(cfg)
}

func storeOf(cfg *config.Config) *Store {
	return &Store{
		Dir:           filepath.Join(cfg.ProfileDir(cfg.Profile()), "memories"),
		MemoryLimit:   positive(cfg.GetInt(memoryconfig.MemoryLimit), memoryconfig.DefaultMemoryLimit),
		UserLimit:     positive(cfg.GetInt(memoryconfig.UserLimit), memoryconfig.DefaultUserLimit),
		MemoryOn:      cfg.GetBool(memoryconfig.MemoryEnabled),
		UserOn:        cfg.GetBool(memoryconfig.UserEnabled),
		PendingExpiry: cfg.GetDuration(memoryconfig.PendingExpiry),
	}
}

func positive(value, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}

// Enabled reports whether writes to target are enabled.
func (s *Store) Enabled(target string) bool {
	if target == User {
		return s.UserOn
	}
	return s.MemoryOn
}

// On returns enabled targets in tool-schema order.
func (s *Store) On() []string {
	var on []string
	for _, target := range []string{Notes, User} {
		if s.Enabled(target) {
			on = append(on, target)
		}
	}
	return on
}

// Path returns the filesystem path for target.
func (s *Store) Path(target string) string {
	if target == User {
		return filepath.Join(s.Dir, "USER.md")
	}
	return filepath.Join(s.Dir, "MEMORY.md")
}

// Limit returns the character limit for target.
func (s *Store) Limit(target string) int {
	if target == User {
		return s.UserLimit
	}
	return s.MemoryLimit
}

// Entries returns a copy of target's entries from disk, or nil if unreadable.
func (s *Store) Entries(target string) []string {
	return slices.Clone(s.file(target).entries)
}

// Count returns the character count currently used by target.
func (s *Store) Count(target string) int { return s.file(target).used }

// Held returns target's entries and current character count.
func (s *Store) Held(target string) ([]string, int) {
	file := s.file(target)
	return slices.Clone(file.entries), file.used
}

// notesFile holds cached parsed entries, character count, and modification time for a note file.
type notesFile struct {
	entries  []string
	used     int
	modified time.Time
}

// notesRead caches parsed note files by path.
var notesRead parsed[notesFile]

// file loads and caches target's entries when the file version has settled on disk.
func (s *Store) file(target string) notesFile {
	path := s.Path(target)
	version, settled := fsx.Settled(path)
	info, err := look(path)
	if err != nil {
		raw, _ := readFile(path)
		entries := strs.Unique(Parse(raw))
		return notesFile{entries: entries, used: size(entries)}
	}
	kept, ok, generation := notesRead.get(path, version, settled)
	if ok {
		return kept
	}
	raw, readable := readFile(path)
	entries := strs.Unique(Parse(raw))
	file := notesFile{entries: entries, used: size(entries), modified: info.ModTime()}
	if readable && settled {
		notesRead.put(path, version, file, generation)
	}
	return file
}

// parsed caches immutable parsed file values keyed by path and settled fsx version.
type parsed[T any] struct {
	mu    sync.Mutex
	files map[string]parsedFile[T]
	// order tracks LRU eviction order from oldest to most recently used.
	order []string
	// generation increments on invalidation to prevent stale reads from populating the cache after a write.
	generation uint64
}

type parsedFile[T any] struct {
	version string
	value   T
}

// parsedFiles caps the number of cached parsed files per cache instance.
const parsedFiles = 64

// look stats path.
func look(path string) (os.FileInfo, error) {
	return os.Stat(path)
}

// get returns the cached value for path if settled and matching version, along with the current generation.
func (p *parsed[T]) get(path, version string, settled bool) (T, bool, uint64) {
	p.mu.Lock()
	kept, ok := p.files[path]
	generation := p.generation
	if ok {
		p.touch(path)
	}
	p.mu.Unlock()
	if !ok || !settled || version == "" || kept.version != version {
		var none T
		return none, false, generation
	}
	return kept.value, true, generation
}

// put stores a parsed value for path if the cache generation has not advanced since reading.
func (p *parsed[T]) put(path, version string, value T, generation uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.generation != generation {
		return
	}
	if p.files == nil {
		p.files = map[string]parsedFile[T]{}
	}
	p.files[path] = parsedFile[T]{version: version, value: value}
	p.touch(path)
	for len(p.order) > parsedFiles {
		delete(p.files, p.order[0])
		p.order = p.order[1:]
	}
}

// forget invalidates any cached entry for path and advances the cache generation.
func (p *parsed[T]) forget(path string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.generation++
	delete(p.files, path)
	p.order = slices.DeleteFunc(p.order, func(kept string) bool { return kept == path })
}

// touch moves path to the end of the LRU list. Caller must hold p.mu.
func (p *parsed[T]) touch(path string) {
	p.order = append(slices.DeleteFunc(p.order, func(kept string) bool { return kept == path }), path)
}

// Block formats target's entries as a system prompt section, omitting flagged entries, or returns "" if empty.
func (s *Store) Block(target string) string {
	file := s.file(target)
	entries := file.entries
	if len(entries) == 0 {
		return ""
	}
	name := filepath.Base(s.Path(target))
	shown := make([]string, len(entries))
	for i, entry := range entries {
		shown[i] = s.sanitize(entry, name)
	}
	content := strings.Join(shown, Delimiter)
	// Report character utilization based on stored entries regardless of any redacted placeholders.
	limit := s.Limit(target)
	used := file.used
	return fmt.Sprintf("## %s (%d%% full, %s of %s characters)\n\n%s", Heading(target), min(100, used*100/max(limit, 1)),
		strs.Thousands(used), strs.Thousands(limit), content)
}

// sanitize replaces entries flagged by the strict threat scan with a user-visible warning placeholder.
func (s *Store) sanitize(entry, file string) string {
	pattern := s.Threat(entry)
	if pattern == "" {
		return entry
	}
	return fmt.Sprintf("[Omitted an entry in %s matching %s, a pattern that could steer the agent. You can remove it from that file.]", file, pattern)
}

// Threat returns the first strict prompt-injection pattern matched by text under this store's scanner, or "".
func (s *Store) Threat(text string) string {
	var scans *prompt.Scanner
	if s != nil {
		scans = s.scans
	}
	found := scans.Threats(text, prompt.Strict)
	if len(found) == 0 {
		return ""
	}
	return found[0]
}

// Threat returns the first strict prompt-injection pattern matched by text under the base scanner, or "".
func Threat(text string) string {
	return (*Store)(nil).Threat(text)
}

// Apply atomically validates and applies ops to target under the file lock.
func (s *Store) Apply(ctx context.Context, target string, ops []Op) (Result, error) {
	return s.batch(ctx, target, ops, true)
}

// Resolve validates ops and identifies target entries under lock without modifying disk.
func (s *Store) Resolve(ctx context.Context, target string, ops []Op) (Result, error) {
	return s.batch(ctx, target, ops, false)
}

// Add appends a single entry to target.
func (s *Store) Add(ctx context.Context, target, text string) (Result, error) {
	return s.Apply(ctx, target, []Op{{Action: OpAdd, Content: text}})
}

// Set replaces entry with text in target, or removes entry if text is blank.
func (s *Store) Set(ctx context.Context, target, entry, text string) (Result, error) {
	if strings.TrimSpace(text) == "" {
		return s.Remove(ctx, target, entry)
	}
	return s.Apply(ctx, target, []Op{{Action: OpPatch, Old: entry, Content: strings.TrimSpace(text), Pinned: entry}})
}

// Remove deletes entry from target.
func (s *Store) Remove(ctx context.Context, target, entry string) (Result, error) {
	return s.Apply(ctx, target, []Op{{Action: OpRemove, Old: entry, Pinned: entry}})
}

func (s *Store) batch(ctx context.Context, target string, ops []Op, commit bool) (Result, error) {
	if len(ops) == 0 {
		return Result{Problem: Invalid, Detail: "operations"}, nil
	}
	path := s.Path(target)
	limit := s.Limit(target)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return Result{}, err
	}
	release, err := fsx.Lock(ctx, path+".lock", lockWait)
	if err != nil {
		return Result{}, err
	}
	defer release()
	raw, readable := readFile(path)
	if !readable {
		return Result{Problem: Unreadable}, nil
	}
	entries := strs.Unique(Parse(raw))
	working := slices.Clone(entries)
	out := Result{Entries: entries, Limit: limit, Picked: make([]string, len(ops))}
	for i, op := range ops {
		refused := s.apply(&working, op, &out, i)
		if !refused.OK() {
			refused.At, refused.Action, refused.Entries, refused.Limit, refused.Used = i+1, op.Action, entries, limit, size(entries)
			return refused, nil
		}
	}
	working = strs.Unique(working)
	if len(entries) > 0 && len(working) == 0 && !(len(ops) == 1 && ops[0].Action == OpRemove) {
		return Result{Problem: Emptying, Entries: entries, Used: size(entries), Limit: limit}, nil
	}
	total := size(working)
	if total > limit && total > size(entries) {
		return Result{Problem: Full, Entries: entries, Used: total, Limit: limit}, nil
	}
	out.Used = total
	if !commit {
		out.Added, out.Patches, out.Removed, out.Duplicate = nil, nil, nil, false
		return out, nil
	}
	out.Duplicate = len(ops) == 1 && ops[0].Action == OpAdd && slices.Equal(working, entries)
	if !out.Duplicate {
		before := time.Now()
		if info, err := look(path); err == nil {
			before = info.ModTime()
		}
		err := fsx.Replace(path, []byte(strings.Join(working, Delimiter)), 0o600)
		notesRead.forget(path)
		if err != nil {
			return Result{}, fmt.Errorf("failed to write %s: %w", filepath.Base(path), err)
		}
		fresh := slices.Clone(out.Added)
		for _, patch := range out.Patches {
			fresh = append(fresh, patch.After)
		}
		s.stamp(ctx, target, working, fresh, before)
	}
	return out, nil
}

// apply executes one operation against working and records the change in out, returning Fine on success.
func (s *Store) apply(working *[]string, op Op, out *Result, at int) Result {
	content, old := op.Content, op.Old
	if op.Action != OpPatch {
		content, old = strings.TrimSpace(content), strings.TrimSpace(old)
	}
	switch op.Action {
	case OpAdd:
		if content == "" {
			return Result{Problem: Invalid, Detail: "content"}
		}
		if pattern := s.Threat(content); pattern != "" {
			return Result{Problem: Flagged, Detail: pattern}
		}
		if !slices.Contains(*working, content) {
			*working = append(*working, content)
			out.Added = append(out.Added, content)
		}
		return Result{}
	case OpPatch, OpRemove:
	default:
		return Result{Problem: Invalid, Detail: "action"}
	}
	if strings.TrimSpace(old) == "" {
		return Result{Problem: Invalid, Detail: "old_text"}
	}
	if op.Action == OpPatch && strings.TrimSpace(content) == "" {
		return Result{Problem: Invalid, Detail: "content"}
	}
	index := -1
	if op.Pinned != "" {
		if index = slices.Index(*working, op.Pinned); index < 0 {
			return Result{Problem: Stale, Old: op.Pinned}
		}
	} else {
		found := matches(*working, old)
		if distinct := strs.Unique(pick(*working, found)); len(distinct) > 1 {
			return Result{Problem: Ambiguous, Old: old, Matches: distinct}
		}
		if len(found) == 0 {
			return Result{Problem: NoMatch, Old: old, Closest: closest(*working, old)}
		}
		index = found[0]
	}
	entry := (*working)[index]
	out.Picked[at] = entry
	if op.Action == OpRemove {
		*working = slices.Delete(*working, index, index+1)
		out.Removed = append(out.Removed, entry)
		return Result{}
	}
	var patched string
	if strings.Contains(entry, old) {
		if n := occurrences(entry, old); n > 1 {
			return Result{Problem: Repeated, Old: old, Count: n}
		}
		// Trim whitespace on the patched entry to match the canonical format parsed from disk.
		patched = strings.TrimSpace(strings.Replace(entry, old, content, 1))
	} else {
		start, end, n := foldedSpan(entry, old)
		if n == 0 {
			return Result{Problem: NoMatch, Old: old, Closest: []string{entry}}
		}
		if n > 1 {
			return Result{Problem: Repeated, Old: old, Count: n}
		}
		replacement := content
		if trimFoldSpaceLeft(old) != old {
			replacement = trimFoldSpaceLeft(replacement)
		}
		if trimFoldSpaceRight(old) != old {
			replacement = trimFoldSpaceRight(replacement)
		}
		patched = strings.TrimSpace(entry[:start] + replacement + entry[end:])
	}
	if patched == entry {
		return Result{Problem: Unchanged, Old: old}
	}
	if pattern := s.Threat(patched); pattern != "" && s.Threat(entry) == "" {
		return Result{Problem: Flagged, Detail: pattern}
	}
	(*working)[index] = patched
	out.Patches = append(out.Patches, Patched{Before: entry, After: patched})
	return Result{}
}

func pick(entries []string, at []int) []string {
	out := make([]string, len(at))
	for i, index := range at {
		out[i] = entries[index]
	}
	return out
}

// occurrences counts occurrences of span in text, including overlapping matches.
func occurrences(text, span string) int {
	n := 0
	for i := 0; i+len(span) <= len(text); i++ {
		if strings.HasPrefix(text[i:], span) {
			n++
		}
	}
	return n
}

// folds normalizes smart quotes and dashes to ASCII equivalents for fuzzy matching.
var folds = sync.OnceValue(func() map[rune]rune {
	return map[rune]rune{
		'"': '\'', '`': '\'', 0x2018: '\'', 0x2019: '\'', 0x201a: '\'', 0x201b: '\'', 0x201c: '\'', 0x201d: '\'', 0x201e: '\'', 0x201f: '\'',
		0x2010: '-', 0x2011: '-', 0x2012: '-', 0x2013: '-', 0x2014: '-', 0x2015: '-', 0x2212: '-',
	}
})

// fold normalizes quotes, dashes, and whitespace for fallback substring matching.
func fold(text string) string {
	text = strings.ReplaceAll(text, `\n`, " ")
	return strs.Line(strings.Map(func(r rune) rune {
		if f, ok := folds()[r]; ok {
			return f
		}
		return r
	}, text))
}

// foldSpans returns fold(text) alongside original byte start and end offsets in text for each byte of the folded string.
func foldSpans(text string) (string, []int, []int) {
	var (
		buf                   []byte
		starts, ends          []int
		tmp                   [utf8.UTFMax]byte
		hasWord, pendingSpace bool
		spaceStart, spaceEnd  int
	)
	folded := folds()
	for i := 0; i < len(text); {
		if i+2 <= len(text) && text[i] == '\\' && text[i+1] == 'n' {
			if hasWord {
				if !pendingSpace {
					spaceStart = i
				}
				spaceEnd, pendingSpace = i+2, true
			}
			i += 2
			continue
		}
		r, w := utf8.DecodeRuneInString(text[i:])
		if unicode.IsSpace(r) {
			if hasWord {
				if !pendingSpace {
					spaceStart = i
				}
				spaceEnd, pendingSpace = i+w, true
			}
			i += w
			continue
		}
		if pendingSpace {
			buf = append(buf, ' ')
			starts = append(starts, spaceStart)
			ends = append(ends, spaceEnd)
			pendingSpace = false
		}
		if f, ok := folded[r]; ok {
			r = f
		}
		n := utf8.EncodeRune(tmp[:], r)
		buf = append(buf, tmp[:n]...)
		for range n {
			starts = append(starts, i)
			ends = append(ends, i+w)
		}
		hasWord = true
		i += w
	}
	return string(buf), starts, ends
}

// foldedSpan maps old onto entry under fold normalization, returning the original byte span in entry and match count.
func foldedSpan(entry, old string) (start, end, count int) {
	needle := fold(old)
	if needle == "" || !strings.ContainsFunc(needle, alnum) {
		return 0, 0, 0
	}
	folded, starts, ends := foldSpans(entry)
	count = occurrences(folded, needle)
	if count != 1 {
		return 0, 0, count
	}
	at := strings.Index(folded, needle)
	return starts[at], ends[at+len(needle)-1], 1
}

func trimFoldSpaceLeft(s string) string {
	for len(s) > 0 {
		if strings.HasPrefix(s, `\n`) {
			s = s[2:]
			continue
		}
		r, w := utf8.DecodeRuneInString(s)
		if !unicode.IsSpace(r) {
			break
		}
		s = s[w:]
	}
	return s
}

func trimFoldSpaceRight(s string) string {
	for len(s) > 0 {
		if strings.HasSuffix(s, `\n`) {
			s = s[:len(s)-2]
			continue
		}
		r, w := utf8.DecodeLastRuneInString(s)
		if !unicode.IsSpace(r) {
			break
		}
		s = s[:len(s)-w]
	}
	return s
}

func alnum(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// matches returns indices of entries matching old: exact full match first, then exact substring, then folded match.
func matches(entries []string, old string) []int {
	var whole, exact []int
	for i, entry := range entries {
		if entry == old {
			whole = append(whole, i)
		}
		if strings.Contains(entry, old) {
			exact = append(exact, i)
		}
	}
	if len(whole) > 0 {
		return whole
	}
	if len(exact) > 0 {
		return exact
	}
	needle := fold(old)
	if !strings.ContainsFunc(needle, alnum) {
		return nil
	}
	var out []int
	for i, entry := range entries {
		if strings.Contains(fold(entry), needle) {
			out = append(out, i)
		}
	}
	return out
}

// Words returns the set of lowercase alphanumeric/underscore tokens in text.
func Words(text string) map[string]bool {
	out := map[string]bool{}
	for _, word := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !alnum(r) && r != '_' }) {
		out[word] = true
	}
	return out
}

// closest returns up to 3 entries sharing at least 30% of old's word tokens.
func closest(entries []string, old string) []string {
	wanted := Words(old)
	if len(wanted) == 0 {
		return nil
	}
	type scored struct {
		score float64
		at    int
	}
	var ranked []scored
	for i, entry := range entries {
		shared := 0
		for word := range Words(entry) {
			if wanted[word] {
				shared++
			}
		}
		ranked = append(ranked, scored{float64(shared) / float64(len(wanted)), i})
	}
	slices.SortStableFunc(ranked, func(a, b scored) int {
		switch {
		case a.score > b.score:
			return -1
		case a.score < b.score:
			return 1
		}
		return a.at - b.at
	})
	var near []string
	for k := 0; k < len(ranked) && k < 3; k++ {
		if ranked[k].score >= 0.3 {
			near = append(near, entries[ranked[k].at])
		}
	}
	return near
}

// readFile reads and normalizes path as UTF-8. Missing files return ("", true), while unreadable or invalid UTF-8 files return ("", false).
func readFile(path string) (string, bool) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", true
	}
	if err != nil {
		return "", false
	}
	if !utf8.Valid(data) {
		return "", false
	}
	return unified(string(data)), true
}

// unified strips any leading UTF-8 BOM and normalizes line endings to LF.
func unified(text string) string {
	text = strings.TrimPrefix(text, "\xef\xbb\xbf")
	return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
}

// Parse splits raw file content on Delimiter, trimming whitespace and dropping empty entries.
func Parse(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, Delimiter) {
		if entry := strings.TrimSpace(part); entry != "" {
			out = append(out, entry)
		}
	}
	return out
}

// size returns the total rune count of entries joined by Delimiter.
func size(entries []string) int { return runes(strings.Join(entries, Delimiter)) }

func runes(text string) int { return utf8.RuneCountInString(text) }
