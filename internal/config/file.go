package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config/remote"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// store abstracts one configuration scope (global config.yaml, profile config.yaml, or Remote Config) preserving key spelling and ordering.
type layer interface {
	// Return a copy of the value at key, or nil if absent.
	get(key keyPath) any
	// Report whether key exists in this store.
	holds(key keyPath) bool
	// Return a deep copy of all stored values.
	all() map[string]any
	// Return map key names under key in stored order, or nil if key is not a map.
	order(key keyPath) []string
	// Reload backing data.
	load() error
	// Persist value under key, or remove key when value is nil.
	set(key keyPath, value any) error
	// Rename the final key segment in place, preserving children; no-op if missing.
	// Case-insensitive stores allow renaming purely by letter case.
	rename(key keyPath, to string, place *declared) error
	// Return why writes cannot currently save (e.g., parse error), or nil when writable.
	writable() error
	// Return a user-facing description of the backing storage target.
	where() string
	// Return the Remote Config lock level covering key, or empty if unlocked.
	locked(key keyPath) string
	// Take a read snapshot: reads see current state while writes still mutate the live store.
	stand() *stoodLayer
}

// snapshot implements a store backed by a cached point-in-time map for reads while delegating writes live.
type stoodLayer struct {
	layer
	// Cached root values, original key spellings, and per-map key ordering keyed by parent path.
	tree  map[string]any
	names map[string][]string
	// Keys locked by Remote Config levels above the profile lock.
	locks []remote.Lock
	// Whether explicit null keys count as present (true for Remote Config).
	nulls bool
}

func (s *stoodLayer) get(key keyPath) any {
	value, _ := lookup(s.tree, key)
	return copied(value)
}

func (s *stoodLayer) holds(key keyPath) bool {
	value, ok := lookup(s.tree, key)
	return ok && (s.nulls || value != nil)
}

func (s *stoodLayer) all() map[string]any {
	all, _ := copied(s.tree).(map[string]any)
	return all
}

func (s *stoodLayer) order(key keyPath) []string {
	return orderIn(s.tree, s.names, key)
}

func (s *stoodLayer) locked(key keyPath) string {
	for _, lock := range s.locks {
		if covers(lock.Path, key) {
			return lock.Level
		}
	}
	return ""
}

func (s *stoodLayer) stand() *stoodLayer {
	return s
}

// errStream receives user-visible config warnings alongside logs (such as broken config files or ignored admin files).
var NoticeOut io.Writer = os.Stderr

// tell warns the user (via the registered UI teller or errStream) and writes a masked log record excluded from terminal display.
func (c *core) tell(notice, record, path string) {
	notice, record = redact.Logged(notice), redact.Logged(record)
	c.toldMu.Lock()
	teller := c.teller
	c.toldMu.Unlock()
	if teller != nil {
		teller(record)
	} else {
		fmt.Fprintln(NoticeOut, notice)
	}
	log.Warn().Bool(logx.Told, true).Str("path", path).Msg(record)
}

// setTeller installs the UI warning handler used once interactive windows start.
func (c *Config) Telling(teller func(text string)) {
	c.toldMu.Lock()
	defer c.toldMu.Unlock()
	c.teller = teller
}

// version returns the fsx.Version stamp for path, or empty if the file is absent.
func version(path string) string {
	return fsx.Version(path)
}

// versions combines file stamps across paths and reports whether all stamps are settled via fsx.Settled.
func versions(paths ...string) (string, bool) {
	stamps, all := make([]string, len(paths)), true
	for i, path := range paths {
		stamp, settled := fsx.Settled(path)
		stamps[i], all = stamp, all && settled
	}
	return strings.Join(stamps, "|"), all
}

// fileLayer manages one scope's config.yaml, caching reads by version stamp, falling back to last-good or backup copies on errors,
// and preserving user formatting and comments on writes.
type fileLayer struct {
	core *core
	path string
	mu   sync.RWMutex
	// Serializes writes within this goroutine alongside the cross-process batch file lock (batch.go).
	// Re-entrant calls from the same goroutine join the active lock.
	writing sync.Mutex
	// Owning goroutine ID, lock nesting depth, and cross-process release function while holding mu.
	owning sync.Mutex
	owner  uint64
	depth  int
	unlock func()
	// Parsed map values preserving original file key spellings.
	tree map[string]any
	// Key ordering per map path as parsed from the file.
	names map[string][]string
	// Last observed version stamp and whether fsx.Settled marked it cacheable.
	seen    string
	settled bool
	// Raw bytes and cached parsed tree from the last valid read to avoid reparsing unchanged bytes.
	parsed      []byte
	parsedTree  map[string]any
	parsedNames map[string][]string
	// Raw bytes from the last read (nil when absent) to notify Fresh before parsing.
	took []byte
	// Whether the file has been read once and whether a valid parse succeeded in this process.
	read, good bool
	// Last read error and active Fallback source while serving a fallback.
	failed   error
	fallback Fallback
	// Cached latest valid backup copy parsed once when fallback is active.
	spare *goodCopy
}

// goodCopy caches the newest valid backup copy along with its version stamp and key order.
type goodCopy struct {
	stamp   string
	settled bool
	tree    map[string]any
	names   map[string][]string
}

// Fallback identifies the source used when a config file cannot be read or parsed.
type Fallback int

const (
	// Active file parsed cleanly.
	Fresh Fallback = iota
	// In-memory state from the last valid parse in this process.
	LastGood
	// Newest valid backup copy on disk.
	GoodCopy
	// No usable config; defaults apply.
	Defaults
)

// status reports the fallback behavior shown in unreadable-file warnings.
func (f Fallback) status() string {
	switch f {
	case LastGood:
		return "Until it is fixed, icebath uses the settings from before the edit, so recent changes do not apply."
	case GoodCopy:
		return "Until it is fixed, icebath uses the last working settings, so recent changes do not apply."
	}
	return "Until it is fixed, icebath uses default settings, so saved settings do not apply."
}

// Retry note appended to refusal messages for unreadable or invalid config files.
const unsaved = "Nothing was saved, so the file is unchanged."

// ReadError describes a read/parse failure and the fallback source currently serving settings.
type ReadError struct {
	Path     string
	Err      error
	Fallback Fallback
}

// Error returns a user-facing summary of the read/parse error, active fallback, and recovery steps.
func (e *ReadError) Error() string {
	return parseFailure(e.Path, e.Err, e.Fallback.status())
}

func (e *ReadError) Unwrap() error { return e.Err }

// Failed reports whether global (true) or profile (false) settings are currently falling back due to a read/parse error or Remote Config unavailability.
func (c *Config) Failed(global bool) error {
	store := layer(c.shared)
	if !global {
		own, err := c.own()
		if err != nil {
			return err
		}
		store = own
	}
	f, ok := store.(*fileLayer)
	if !ok {
		return nil
	}
	return f.failure()
}

// Failing reports any active fallback error for the store owning key.
func (c *Config) FailedFor(key string) error {
	return c.Failed(c.Global(key))
}

// failed returns the current ReadError for the file, or nil if it reads cleanly.
func (f *fileLayer) failure() error {
	f.current()
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.failed == nil {
		return nil
	}
	return &ReadError{Path: f.path, Err: f.failed, Fallback: f.fallback}
}

// GoneError rejects writes to a deleted profile when its directory no longer exists.
type GoneError struct{ Profile string }

func (e *GoneError) Error() string {
	return fmt.Sprintf("Profile %s does not exist anymore, so nothing was saved to it.", e.Profile)
}

// defaultProfile is the built-in profile created automatically on first write.
const defaultProfile = "default"

// writable rejects writes to deleted named profiles while allowing global and default profile creation.
func (f *fileLayer) gone() error {
	name := f.core.profileOfFile(f.path)
	if name == "" || name == defaultProfile || fsx.IsDir(filepath.Dir(f.path)) {
		return nil
	}
	return &GoneError{Profile: name}
}

// plain recursively replaces Null values with nil for YAML/Remote Config serialization.
func nulled(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for name, item := range v {
			out[name] = nulled(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = nulled(item)
		}
		return out
	}
	if value == Null {
		return nil
	}
	return value
}

func newFile(c *core, path string) *fileLayer {
	return &fileLayer{core: c, path: path, tree: map[string]any{}}
}

// Parse parses YAML config bytes into a map with original key spellings and key order, or an error if not a root mapping.
func parse(data []byte) (*yaml.Node, map[string]any, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, nil, err
	}
	node := content(&doc)
	if node == nil {
		return &doc, map[string]any{}, nil
	}
	var value any
	if err := node.Decode(&value); err != nil {
		return nil, nil, err
	}
	settings, ok := plain(value).(map[string]any)
	if !ok {
		return nil, nil, &shapeError{kind: kindOf(value)}
	}
	// Every edit finds and renames keys by the text of the key node.
	PlainKeys(node)
	return &doc, settings, nil
}

// Diagnose returns why YAML bytes fail to parse into settings, or nil if valid.
func Problem(data []byte) error {
	_, _, err := parse(data)
	return err
}

// shapeError reports that a YAML document root is not a key-value mapping.
type shapeError struct{ kind string }

func (e *shapeError) Error() string {
	return "the file must contain a mapping of named settings instead of " + e.kind
}

// shapeKind describes a YAML root node type in error messages.
func kindOf(doc any) string {
	switch doc.(type) {
	case []any:
		return "a list"
	case string:
		return "plain text"
	case bool:
		return "true or false"
	case int, int64, uint64, float64:
		return "a number"
	}
	return "something else"
}

// load returns the current decoded map and per-map key ordering, reloading if the version stamp changed or was unsettled.
func (f *fileLayer) current() (map[string]any, map[string][]string) {
	f.mu.RLock()
	tree, names, fresh := f.tree, f.names, f.read && f.settled && f.seen == version(f.path)
	f.mu.RUnlock()
	if fresh {
		return tree, names
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.read || !f.settled || f.seen != version(f.path) {
		f.reread()
	}
	return f.tree, f.names
}

func (f *fileLayer) get(key keyPath) any {
	tree, _ := f.current()
	value, _ := lookup(tree, key)
	return copied(value)
}

func (f *fileLayer) holds(key keyPath) bool {
	tree, _ := f.current()
	value, ok := lookup(tree, key)
	return ok && value != nil
}

func (f *fileLayer) all() map[string]any {
	tree, _ := f.current()
	all, _ := copied(tree).(map[string]any)
	return all
}

func (f *fileLayer) order(key keyPath) []string {
	tree, names := f.current()
	return orderIn(tree, names, key)
}

func (f *fileLayer) stand() *stoodLayer {
	tree, names := f.current()
	return &stoodLayer{layer: f, tree: tree, names: names}
}

// order returns sorted/ordered map keys under path, returning nil if absent.
func orderIn(tree map[string]any, names map[string][]string, key keyPath) []string {
	r := walked(tree, key)
	if !r.found {
		return nil
	}
	m, _ := r.node.(map[string]any)
	return ordered(m, names[strings.Join(r.names, "\x00")])
}

// ordered returns map keys using order first, appending any extra keys (such as YAML merge keys) in sorted order.
func ordered(m map[string]any, order []string) []string {
	var out []string
	for _, name := range order {
		if _, ok := m[name]; ok && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(m)) {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

func (f *fileLayer) where() string         { return f.path }
func (f *fileLayer) locked(keyPath) string { return "" }

func (f *fileLayer) load() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reread()
	return nil
}

// reread reloads the file under f.mu, falling back and warning on errors while always retrying unreadable files on the next check.
// The file is read once: a clean parse of new bytes saves those same bytes as a Good backup, and the warning about a broken parse saves
// the bytes that failed as a Corrupt backup. While peeking (Peeking) neither backup is saved.
func (f *fileLayer) reread() {
	f.read = true
	f.seen, f.settled = fsx.Settled(f.path)
	data, err := os.ReadFile(f.path)
	// Report byte changes via Fresh before releasing the read lock.
	if !bytes.Equal(data, f.took) {
		defer f.core.freshened(f.core.profileOfFile(f.path))
	}
	f.took = data
	if errors.Is(err, fs.ErrNotExist) {
		f.tree, f.names, f.good, f.parsed = map[string]any{}, nil, true, nil
		f.failed, f.fallback = nil, Fresh
		return
	}
	if err == nil && f.parsed != nil && bytes.Equal(data, f.parsed) {
		f.tree, f.names = f.parsedTree, f.parsedNames
		f.failed, f.fallback = nil, Fresh
		return
	}
	var doc *yaml.Node
	var next map[string]any
	if err == nil {
		doc, next, err = parse(data)
	}
	if err == nil {
		f.tree, f.names, f.good = next, orderOf(doc), true
		f.parsed, f.parsedTree, f.parsedNames = data, f.tree, f.names
		f.failed, f.fallback = nil, Fresh
		if !f.core.peeking.Load() {
			backup(f.path, Good, BackupKeep, data, f.core.othersKept)
		}
		return
	}
	if osError(err) {
		f.settled = false
	}
	f.broken(err, data)
}

// broken activates the best available fallback on read failure (last good parse, newest valid backup, or empty defaults) and warns once.
// data holds the bytes read when they failed to parse.
func (f *fileLayer) broken(err error, data []byte) {
	if !f.good {
		f.tree, f.names, f.fallback = map[string]any{}, nil, Defaults
		if spare := f.goodCopy(); spare.tree != nil {
			f.tree, f.names, f.fallback = spare.tree, spare.names, GoodCopy
		}
	} else {
		f.fallback = LastGood
	}
	f.failed = err
	f.warn(err, f.fallback.status(), data)
}

// goodCopy returns the newest valid backup copy cached under f.mu, re-scanning if backup stamps changed or were unsettled. One listing
// of the backups gives both the stamps and the copy that is read, so the cached copy is the one those stamps describe.
func (f *fileLayer) goodCopy() *goodCopy {
	copies := Backups(f.path, Good)
	stamp, settled := versions(copies...)
	if spare := f.spare; spare != nil && spare.settled && settled && spare.stamp == stamp {
		return spare
	}
	spare := &goodCopy{stamp: stamp, settled: settled}
	if doc, tree := newestGood(copies); tree != nil {
		spare.tree, spare.names = tree, orderOf(doc)
	}
	f.spare = spare
	return spare
}

// warn reports an unreadable or invalid config file once per file version and saves data, the bytes that failed to parse, as a Corrupt
// backup unless peeking.
func (f *fileLayer) warn(err error, status string, data []byte) {
	if !f.core.once("parse", f.path, version(f.path)) {
		return
	}
	message := parseFailure(f.path, err, status)
	if !osError(err) && !f.core.peeking.Load() {
		if copied, _ := backup(f.path, Corrupt, BackupKeep, data, f.core.othersKept); copied != "" {
			message += " A copy of the broken file was saved to " + copied + "."
		}
	}
	f.core.tell(fmt.Sprintf("⚠ %s\n  Error: %s.", message, details(err)), message+" Error: "+details(err)+".", f.path)
}

// onDisk reads and validates the file under f.mu before a write, rejecting unreadable or invalid files instead of overwriting them.
func (f *fileLayer) onDisk() ([]byte, *yaml.Node, map[string]any, error) {
	data, err := os.ReadFile(f.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, &yaml.Node{}, map[string]any{}, nil
	case err != nil:
		return nil, nil, nil, refuseOverwrite(f.path, "could not be read", err, readFix(err))
	}
	doc, settings, err := parse(data)
	if shape, ok := errors.AsType[*shapeError](err); ok {
		f.warn(err, unsaved, data)
		return nil, nil, nil, refuseOverwrite(f.path, "must be a YAML mapping of named settings, not "+shape.kind, err, f.fixYAML())
	}
	if err != nil {
		f.warn(err, unsaved, data)
		return nil, nil, nil, refuseOverwrite(f.path, "has a formatting error", err, f.fixYAML())
	}
	return data, doc, settings, nil
}

// example renders the commented default template for a new config file (returning nil if generation fails).
// Built before acquiring write locks since template generation reads settings.
func (f *fileLayer) example() []byte {
	text, err := (&Config{core: f.core, profile: f.core.profileOfFile(f.path)}).Example(f == f.core.shared)
	if err != nil {
		log.Warn().Err(err).Str("path", f.path).Msg("Could not generate commented settings template; starting with an empty file")
		return nil
	}
	return text
}

func (f *fileLayer) writable() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, _, _, err := f.onDisk()
	return err
}

// set updates key on disk under write locks, refusing to overwrite unreadable or unparseable files.
func (f *fileLayer) set(key keyPath, value any) error {
	return f.amend(keyPath{}, key, value, nil)
}

// amend updates key in the on-disk file when within matches a table entry (or unconditionally if within is empty).
// Preserves user formatting and comments, normalizes declared key spellings, preserves explicit Nulls, and creates new files from the default template.
func (f *fileLayer) amend(within, key keyPath, value any, declares *declared) error {
	var example []byte
	if value != nil && len(within.parts) == 0 && !fsx.Lexists(f.path) {
		example = f.example()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.gone(); err != nil {
		return err
	}
	text, doc, settings, err := f.onDisk()
	if err != nil {
		return err
	}
	// Normalize key segments against dotted map keys already present in the file.
	key = joined(settings, key)
	if held, _ := lookup(settings, within); len(within.parts) > 0 && !isTable(held) {
		f.reread()
		return nil
	}
	if text == nil && example != nil {
		if guide, _, err := parse(example); err == nil {
			text, doc = example, guide
		}
	}
	empty := content(doc) == nil
	mapping := top(doc)
	respelled := declares.respell(mapping)
	if value == nil {
		if !remove(mapping, key) {
			f.reread()
			return nil
		}
	} else {
		place := declares.walk(key.parts)
		want := place.canon(nulled(value))
		if text != nil && !respelled {
			if existing := exactNode(mapping, key); existing != nil && plainNode(existing) {
				if held, ok := lookup(settings, key); ok && Equal(held, want) {
					f.reread()
					return nil
				}
			}
		}
		var fresh yaml.Node
		if err := fresh.Encode(want); err != nil {
			return err
		}
		if err := put(mapping, key, &fresh, place); err != nil {
			return err
		}
	}
	settle(doc)
	data, err := render(doc, text, empty)
	if err != nil {
		return err
	}
	if err := fsx.Keep(f.path, data, 0o600, f.core.othersKept()); err != nil {
		return err
	}
	f.reread()
	return nil
}

// Rewrite writes full config text to the global or profile config.yaml under write locks, refusing deleted profiles or skipped runs.
// When fresh is true, an existing file is left untouched; returns true if the file was written.
func (c *Config) Rewrite(global bool, text []byte, fresh bool) (bool, error) {
	c.readAgain()
	defer c.readAgain()
	if c.Ignored() {
		return false, &IgnoredError{}
	}
	store := layer(c.shared)
	if !global {
		own, err := c.own()
		if err != nil {
			return false, err
		}
		store = own
	}
	f := fileOf(store)
	if f == nil {
		return false, errors.New("Remote Config manages settings for this profile, so config.yaml cannot be written.")
	}
	release, err := c.holding(store)
	if err != nil {
		return false, err
	}
	defer release()
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.gone(); err != nil {
		return false, err
	}
	if fresh && fsx.Lexists(f.path) {
		return false, nil
	}
	if err := fsx.Keep(f.path, text, 0o600, f.core.othersKept()); err != nil {
		return false, err
	}
	f.reread()
	return true, nil
}

// rename renames an entry key in place on disk, preserving sibling order, comments, formatting, anchors, and references.
// Refuses to overwrite invalid files and leaves missing keys unchanged.
func (f *fileLayer) rename(key keyPath, to string, place *declared) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	text, doc, settings, err := f.onDisk()
	if err != nil {
		return err
	}
	if content(doc) == nil {
		return nil
	}
	key = joined(settings, key)
	mapping := top(doc)
	place.respell(mapping)
	renamed, err := rename(mapping, key, to, place.walk(key.parts[:len(key.parts)-1]).caseless())
	if err != nil || !renamed {
		f.reread()
		return err
	}
	settle(doc)
	data, err := render(doc, text, false)
	if err != nil {
		return err
	}
	if err := fsx.Keep(f.path, data, 0o600, f.core.othersKept()); err != nil {
		return err
	}
	f.reread()
	return nil
}

// isTable reports whether v is a string-keyed map.
func isTable(value any) bool {
	_, ok := value.(map[string]any)
	return ok
}

// fixYAML returns recovery instructions pointing to the backup directory for invalid YAML files.
func (f *fileLayer) fixYAML() string {
	return fmt.Sprintf("Fix it under Settings files in /settings and run the Config files check in /doctor, or copy the newest valid "+
		"backup from %s over config.yaml.", filepath.Clean(BackupsDir(f.path))+"/")
}

// Regexes for locating "line N" and stripping leading yaml error prefixes.
var (
	yamlLine   = lazyRegexp(`line (\d+)`)
	yamlPrefix = lazyRegexp(`^(?:While parsing config: )?(?:yaml: )?(?:line \d+: )?`)
)

// location extracts "line N" from a YAML error message, or "" if absent.
func location(err error) string {
	if m := yamlLine().FindStringSubmatch(err.Error()); m != nil {
		return "line " + m[1]
	}
	return ""
}

// details returns a single-line summary of err with any leading YAML line prefix stripped.
func details(err error) string {
	return strs.Line(yamlPrefix().ReplaceAllString(err.Error(), ""))
}

// osError reports whether err is a filesystem/OS error rather than a YAML parse error.
func osError(err error) bool {
	var pathErr *fs.PathError
	var linkErr *os.LinkError
	var sysErr *os.SyscallError
	var errno syscall.Errno
	return errors.As(err, &pathErr) || errors.As(err, &linkErr) || errors.As(err, &sysErr) || errors.As(err, &errno)
}

const fixPerms = "Fix the file permissions or move the file away."

// readFix returns recovery instructions for OS read errors based on permissions vs. transient failures.
func readFix(err error) string {
	if errors.Is(err, fs.ErrPermission) {
		return fixPerms
	}
	return "Try again, and run the checks in /doctor if it keeps failing."
}

// parseFailure formats a user-facing error message distinguishing OS read errors from YAML parse errors.
func parseFailure(path string, err error, status string) string {
	if osError(err) {
		return fmt.Sprintf("Settings file %s could not be read. %s %s", path, status, readFix(err))
	}
	at, fix := "", "the problem"
	if where := location(err); where != "" {
		at, fix = " at "+where, where
	}
	return fmt.Sprintf("Settings file %s has a formatting error%s. %s Open it under Settings files in /settings, fix %s, then run the "+
		"Config files check in /doctor.", path, at, status, fix)
}

// RefusedError indicates a write was rejected because the target file could not be read or parsed.
type RefusedError struct{ Message string }

func (e *RefusedError) Error() string { return e.Message }

func refuseOverwrite(path, reason string, err error, fix string) error {
	at := ""
	if where := location(err); where != "" {
		at = " at " + where
	}
	return &RefusedError{fmt.Sprintf("Changes were not saved because settings file %s %s%s. %s Error: %s.", path, reason, at, fix, details(err))}
}
