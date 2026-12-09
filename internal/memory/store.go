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

	"github.com/nickheyer/icebath/v2/internal/config"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The two files of the built-in memory
const (
	Notes = "memory"
	User  = "user"
)

// Targets in the order the prompt and the screen show them
func Targets() []string {
	return []string{User, Notes}
}

// Name of the target's file as a user reads it
func Title(target string) string {
	if target == User {
		return "About you"
	}
	return "Notes"
}

// What the target's file holds, as a user reads it
func About(target string) string {
	if target == User {
		return "The agent's notes on who you are and how you work"
	}
	return "The agent's notes on your setup, its tools and lessons learned"
}

// Heading of the target's block of the system prompt
func Heading(target string) string {
	if target == User {
		return "About the user"
	}
	return "Your notes"
}

// Separator of the entries of a file
const Delimiter = "\n§\n"

// Actions of an op
const (
	OpAdd    = "add"
	OpPatch  = "patch"
	OpRemove = "remove"
)

// Longest a write waits for another process holding the file
const lockWait = 10 * time.Second

// What went wrong with a change of the store, Fine when nothing did
type Problem int

const (
	Fine Problem = iota
	// The file is there but could not be read or decoded, so writing it could lose what it holds
	Unreadable
	// An op the store does not take, such as one of an unknown action or one missing its text. Detail names the field
	Invalid
	// Text the strict scan flags. Detail names the pattern
	Flagged
	// The change would grow the file past its limit. Used is what it would hold
	Full
	// The text of the op is in no entry. Closest holds the entries sharing most of its words
	NoMatch
	// The text of the op is in several entries. Matches holds them
	Ambiguous
	// The span is in the entry more than once. Count says how often
	Repeated
	// The patch leaves the entry as it was
	Unchanged
	// The entry a staged write or the screen picked changed since
	Stale
	// The batch would remove every entry, which only a remove of the last one alone may
	Emptying
)

// One entry a change patched: as it was and as it is now
type Patched struct {
	Before, After string
}

// What a change of the store came to
type Result struct {
	Problem Problem
	// Op of a batch the problem is with, counted from 1, and its action; 0 for a problem of the whole change
	At     int
	Action string
	// Text the op named, and the field an invalid op lacks or the pattern flagged text matched
	Old, Detail string
	// Times a repeated span is in its entry
	Count int
	// Entries the change was made against, those closest to what the op named and those it matched
	Entries, Closest, Matches []string
	// Characters the file holds after the change, or would hold, and its limit
	Used, Limit int
	// Entry each destructive op of the batch picked, empty for an add
	Picked []string
	// What the change did
	Added   []string
	Patches []Patched
	Removed []string
	// An add of an entry already there, which changed nothing
	Duplicate bool
}

// Whether the change was made, or may be
func (r Result) OK() bool { return r.Problem == Fine }

// Whether the problem is one of making room or of picking an entry, which a turn retrying the memory tool counts
func (r Result) Consolidating() bool {
	return !r.OK() && r.Problem != Unreadable && r.Problem != Flagged
}

// What the user is shown of a change the store refused, one sentence that begins Not saved. Empty for a change it made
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
		why = "it would hold " + strs.Thousands(r.Used) + " of " + strs.Thousands(r.Limit) + " characters, so the agent makes room first."
	case Emptying:
		why = "it would empty the file."
	case Stale:
		why = "the entry it changes was changed since."
	case Invalid:
		why = "the change was incomplete."
	default:
		why = "the entry it changes was not found as written."
	}
	return "Not saved because " + why
}

// One change of a batch
type Op struct {
	Action  string `json:"action"`
	Content string `json:"content,omitempty"`
	Old     string `json:"old_text,omitempty"`
	// Whole entry the op edits alone, as a staged write or the screen picked it, the text of the op looked for inside it
	Pinned string `json:"pinned,omitempty"`
}

// Whether the op deletes text: a patch or a remove
func (o Op) Destructive() bool { return o.Action == OpPatch || o.Action == OpRemove }

// The change the op makes to its entry as a user reads it: the entry before, empty for an add, and after, empty for a remove
func (o Op) Change() (before, after string) {
	switch o.Action {
	case OpAdd:
		return "", strings.TrimSpace(o.Content)
	case OpRemove:
		return o.Pinned, ""
	}
	return o.Pinned, strings.TrimSpace(strings.Replace(o.Pinned, o.Old, o.Content, 1))
}

// The built-in memory of one profile: MEMORY.md and USER.md in its memories folder, each a list of entries within a character limit. Every
// change holds the file's lock, which other processes and every other change of this one wait for
type Store struct {
	Dir                    string
	MemoryLimit, UserLimit int
	MemoryOn, UserOn       bool
	// How long a write held for the user waits before it is dropped, none for until it is answered
	PendingExpiry time.Duration
}

// Store of the profile of the settings
func StoreOf(cfg *config.Config) *Store {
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

// Whether writes to the target are on
func (s *Store) Enabled(target string) bool {
	if target == User {
		return s.UserOn
	}
	return s.MemoryOn
}

// Files whose writes are on, in the order the tool's schema names them
func (s *Store) On() []string {
	var on []string
	for _, target := range []string{Notes, User} {
		if s.Enabled(target) {
			on = append(on, target)
		}
	}
	return on
}

// Path of the target's file
func (s *Store) Path(target string) string {
	if target == User {
		return filepath.Join(s.Dir, "USER.md")
	}
	return filepath.Join(s.Dir, "MEMORY.md")
}

// Most characters the target may hold
func (s *Store) Limit(target string) int {
	if target == User {
		return s.UserLimit
	}
	return s.MemoryLimit
}

// Entries of the target on disk, none when it can't be read
func (s *Store) Entries(target string) []string {
	return slices.Clone(s.file(target).entries)
}

// Characters the target holds
func (s *Store) Count(target string) int { return s.file(target).used }

// Entries of the target on disk and the characters they hold, none when it can't be read
func (s *Store) Held(target string) ([]string, int) {
	file := s.file(target)
	return slices.Clone(file.entries), file.used
}

// What one file of notes holds: its entries and the characters they hold, and when it last changed, zero when it is not there
type notesFile struct {
	entries  []string
	used     int
	modified time.Time
}

// Files of notes as last read, by path
var notesRead parsed[notesFile]

// The target's file as it stands, read again only when it changed since it was last read. A file that can't be read holds nothing and is
// read again each time, so it is seen once it can be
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

// Files of one kind read and parsed, kept by path while each keeps the version it had when it was read (fsx.Settled), so a read of one
// that did not change since is answered without reading it. Only a read of a settled file is kept, as one changed a moment ago may change
// again without its version moving. What is kept is never changed, so it is shared with every caller
type parsed[T any] struct {
	mu    sync.Mutex
	files map[string]parsedFile[T]
	// Paths kept, the one asked for longest ago first
	order []string
	// Moves whenever a file is forgotten, so a parse begun before a write of this process is not kept after it
	generation uint64
}

type parsedFile[T any] struct {
	version string
	value   T
}

// Most files each kind of parse keeps
const parsedFiles = 64

// The file at the path as it stands
func look(path string) (os.FileInfo, error) {
	return os.Stat(path)
}

// What the file at the path held when it had the version given, false when it was not kept, changed since or is not settled; the
// generation a parse of it begun here is kept under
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

// Keeps what the file at the path held when it had the version given, unless a file was forgotten since the generation the parse began
// in. Past the most kept, the file asked for longest ago goes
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

// Drops what was kept of the file at the path, which this process just wrote
func (p *parsed[T]) forget(path string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.generation++
	delete(p.files, path)
	p.order = slices.DeleteFunc(p.order, func(kept string) bool { return kept == path })
}

// Moves the path to the end of the order, the lock held
func (p *parsed[T]) touch(path string) {
	p.order = append(slices.DeleteFunc(p.order, func(kept string) bool { return kept == path }), path)
}

// Block of the system prompt for the target: its heading, how full it is and its entries, any entry the strict scan flags left out; empty
// for no entries
func (s *Store) Block(target string) string {
	file := s.file(target)
	entries := file.entries
	if len(entries) == 0 {
		return ""
	}
	name := filepath.Base(s.Path(target))
	shown := make([]string, len(entries))
	for i, entry := range entries {
		shown[i] = sanitize(entry, name)
	}
	content := strings.Join(shown, Delimiter)
	// How full the file is, as the limit counts it, whatever notes stand in for entries left out
	limit := s.Limit(target)
	used := file.used
	return fmt.Sprintf("## %s (%d%% full, %s of %s characters)\n\n%s", Heading(target), min(100, used*100/max(limit, 1)),
		strs.Thousands(used), strs.Thousands(limit), content)
}

// Entry as the prompt carries it, a note in place of one the strict scan flags
func sanitize(entry, file string) string {
	pattern := Threat(entry)
	if pattern == "" {
		return entry
	}
	return fmt.Sprintf("[An entry in %s was left out: it matches %s, a pattern of text that could steer the agent. The user can remove it on "+
		"the Memory screen.]", file, pattern)
}

// Pattern of the strict scan the text matches, empty for text that may be kept
func Threat(text string) string {
	found := prompt.Threats(text, prompt.Strict)
	if len(found) == 0 {
		return ""
	}
	return found[0]
}

// Applies add, patch and remove ops at once, all or none, the limit checked on what they make together
func (s *Store) Apply(ctx context.Context, target string, ops []Op) (Result, error) {
	return s.batch(ctx, target, ops, true)
}

// Entry each destructive op of the batch picks now, read under the lock, or the problem applying it would meet. Nothing is written
func (s *Store) Resolve(ctx context.Context, target string, ops []Op) (Result, error) {
	return s.batch(ctx, target, ops, false)
}

// Adds an entry, as the Memory screen adds one
func (s *Store) Add(ctx context.Context, target, text string) (Result, error) {
	return s.Apply(ctx, target, []Op{{Action: OpAdd, Content: text}})
}

// Puts the text in place of the whole entry, as the Memory screen edits one. An emptied entry is removed
func (s *Store) Set(ctx context.Context, target, entry, text string) (Result, error) {
	if strings.TrimSpace(text) == "" {
		return s.Remove(ctx, target, entry)
	}
	return s.Apply(ctx, target, []Op{{Action: OpPatch, Old: entry, Content: strings.TrimSpace(text), Pinned: entry}})
}

// Removes the whole entry, as the Memory screen removes one
func (s *Store) Remove(ctx context.Context, target, entry string) (Result, error) {
	return s.Apply(ctx, target, []Op{{Action: OpRemove, Old: entry, Pinned: entry}})
}

func (s *Store) batch(ctx context.Context, target string, ops []Op, commit bool) (Result, error) {
	if len(ops) == 0 {
		return Result{Problem: Invalid, Detail: "operations"}, nil
	}
	for i, op := range ops {
		if op.Action == OpAdd {
			if pattern := Threat(op.Content); pattern != "" {
				return Result{Problem: Flagged, At: i + 1, Action: op.Action, Detail: pattern}, nil
			}
		}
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
		refused := apply(&working, op, &out, i)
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
			return Result{}, fmt.Errorf("%s could not be written: %w", filepath.Base(path), err)
		}
		fresh := slices.Clone(out.Added)
		for _, patch := range out.Patches {
			fresh = append(fresh, patch.After)
		}
		s.stamp(ctx, target, working, fresh, before)
	}
	return out, nil
}

// Applies one op of a batch to the working entries, recording what it did in the result. The problem it met, Fine when it went
func apply(working *[]string, op Op, out *Result, at int) Result {
	content, old := op.Content, op.Old
	if op.Action != OpPatch {
		content, old = strings.TrimSpace(content), strings.TrimSpace(old)
	}
	switch op.Action {
	case OpAdd:
		if content == "" {
			return Result{Problem: Invalid, Detail: "content"}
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
	if !strings.Contains(entry, old) {
		return Result{Problem: NoMatch, Old: old, Closest: []string{entry}}
	}
	if n := occurrences(entry, old); n > 1 {
		return Result{Problem: Repeated, Old: old, Count: n}
	}
	// Trimmed as the file gives every entry back, so what the change counts and reports is what is read again
	patched := strings.TrimSpace(strings.Replace(entry, old, content, 1))
	if patched == entry {
		return Result{Problem: Unchanged, Old: old}
	}
	if pattern := Threat(patched); pattern != "" {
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

// Times the span is in the text, overlapping ones counted
func occurrences(text, span string) int {
	n := 0
	for i := 0; i+len(span) <= len(text); i++ {
		if strings.HasPrefix(text[i:], span) {
			n++
		}
	}
	return n
}

// Quote and dash characters a model types differently from the stored entry
var folds = map[rune]rune{
	'"': '\'', '`': '\'', 0x2018: '\'', 0x2019: '\'', 0x201a: '\'', 0x201b: '\'', 0x201c: '\'', 0x201d: '\'', 0x201e: '\'', 0x201f: '\'',
	0x2010: '-', 0x2011: '-', 0x2012: '-', 0x2013: '-', 0x2014: '-', 0x2015: '-', 0x2212: '-',
}

// Text with quotes, dashes and runs of space folded, which old_text is matched by when it is not found as typed
func fold(text string) string {
	text = strings.ReplaceAll(text, `\n`, " ")
	return strs.Line(strings.Map(func(r rune) rune {
		if f, ok := folds[r]; ok {
			return f
		}
		return r
	}, text))
}

func alnum(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// Indexes of the entries old names: a whole entry first, otherwise those holding it exactly, otherwise as folded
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

// Lower case words of the text
func Words(text string) map[string]bool {
	out := map[string]bool{}
	for _, word := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !alnum(r) && r != '_' }) {
		out[word] = true
	}
	return out
}

// Up to three entries sharing most of the text's words, those sharing under a third left out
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

// Text of the file and whether it could be read: a missing file reads as empty, one that exists and can't be read or decoded does not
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

// Text as the store reads it: a leading byte order mark dropped and every line break a newline
func unified(text string) string {
	text = strings.TrimPrefix(text, "\xef\xbb\xbf")
	return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
}

// Entries of the text of a file: split on the whole delimiter, so a bare section sign stays, each trimmed and none empty
func Parse(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, Delimiter) {
		if entry := strings.TrimSpace(part); entry != "" {
			out = append(out, entry)
		}
	}
	return out
}

// Characters the entries hold as the file keeps them
func size(entries []string) int { return runes(strings.Join(entries, Delimiter)) }

func runes(text string) int { return utf8.RuneCountInString(text) }
