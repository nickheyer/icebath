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
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config/remote"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Settings of one scope: config.yaml at the top of the config folder or in a profile's folder, or what Remote Config holds for a profile.
// Every name is kept as it is spelled, and a key answers to it as keyPath says
type layer interface {
	// Value under the key, a copy, nil when there is none
	get(key keyPath) any
	// Whether it holds a value under the key
	holds(key keyPath) bool
	// Everything it holds, a copy
	all() map[string]any
	// Names of the mapping under the key in the order it holds them, none when it holds no mapping there
	order(key keyPath) []string
	// Reads it again
	load() error
	// Saves the value under the key, nil removing the key and everything under it
	set(key keyPath, value any) error
	// Gives the name at the end of the key another name, keeping all it holds as it holds it. Nothing for a key it holds nothing under.
	// Where the place takes names in any case, to may spell the same name otherwise
	rename(key keyPath, to string, place *declared) error
	// Why a write can't be saved now, such as a file that does not read or parse, nil when it can
	writable() error
	// Where its writes go, as a user reads it
	where() string
	// Level of Remote Config that locks the key, empty when none does
	locked(key keyPath) string
	// The scope as it holds now, read once: every read of it answers from what it held at this moment, every write goes to the scope
	stand() *stoodLayer
}

// Settings of one scope as a reading found them the first time it read through the scope: each read answers from what the scope held then,
// each write goes to the scope itself
type stoodLayer struct {
	layer
	// Everything the scope held, every name as it spells it, and the order of the names of each mapping, by the names on the way to it
	tree  map[string]any
	names map[string][]string
	// Keys the levels of Remote Config above the profile lock, for the scope Remote Config holds
	locks []remote.Lock
	// Whether a key held with no value counts as held, as Remote Config counts it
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

// Stream the warnings about the settings go to besides the log, as the user at the terminal reads them: a config file that does not read
// or parse, an administrator's file Remote Config ignores
var NoticeOut io.Writer = os.Stderr

// Gives a warning about the file of settings at the path to the user, and to the log as a record the terminal never shows: through the
// teller once one is named, so it reaches the window of every profile, otherwise on the terminal
func (c *core) tell(notice, record, path string) {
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

// Names how the warnings about the settings files reach the user from now on, such as a broken config.yaml found while a window runs:
// the windows show it rather than the terminal they draw over
func (c *Config) Telling(teller func(text string)) {
	c.toldMu.Lock()
	defer c.toldMu.Unlock()
	c.teller = teller
}

// Version of a file as reads compare it, as fsx.Version stamps it. Empty when it is not there
func version(path string) string {
	return fsx.Version(path)
}

// Versions of the files at the paths as one stamp, and whether every one was settled (fsx.Settled), so what was read from them may be kept
// while the stamp stays
func versions(paths ...string) (string, bool) {
	stamps, all := make([]string, len(paths)), true
	for i, path := range paths {
		stamp, settled := fsx.Settled(path)
		stamps[i], all = stamp, all && settled
	}
	return strings.Join(stamps, "|"), all
}

// config.yaml of one scope, read again whenever its version changes: one stat for each read of a setting, as reads cache by the version of
// the file. A read that fails keeps what the last good read gave, otherwise the newest good copy kept beside the file, and says why once
// for each version of the file. A write changes the file where the change is and keeps the rest as the user wrote it
type fileLayer struct {
	core *core
	path string
	mu   sync.RWMutex
	// Held by one goroutine's writes at a time, together with the lock beside the file (batch.go). A write nested inside another write of
	// the same goroutine joins it
	writing sync.Mutex
	// Goroutine that holds writing, how many of its writes hold it now, and the release of the lock beside the file. Under owning
	owning sync.Mutex
	owner  uint64
	depth  int
	unlock func()
	// Settings of the file as last read, every name as the file spells it
	tree map[string]any
	// Names of each mapping of the file as last read in the order it writes them, by the names on the way to it
	names map[string][]string
	// Version of the file the last read saw, and whether it was settled then (fsx.Settled), so the read serves while the version stays;
	// one of a file changed too lately to tell is read again
	seen    string
	settled bool
	// Bytes the last good read parsed and what they gave, so a read of the same bytes again neither parses nor copies them
	parsed      []byte
	parsedTree  map[string]any
	parsedNames map[string][]string
	// Bytes the last read found, nil for a file not there, so a read that finds others tells Fresh before anything reads them
	took []byte
	// Whether the file was read once at all, and whether it parsed once in this process, so a broken file goes on serving what it held then
	read, good bool
}

func newFile(c *core, path string) *fileLayer {
	return &fileLayer{core: c, path: path, tree: map[string]any{}}
}

// Document of YAML text and the settings it holds, every name as the text spells it. An error saying why it does not parse to a mapping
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
	return &doc, settings, nil
}

// Why the text of a config file gives no settings, nil when a read of it does: the same reading every config.yaml is read with
func Problem(data []byte) error {
	_, _, err := parse(data)
	return err
}

// Document whose top is not a mapping of settings
type shapeError struct{ kind string }

func (e *shapeError) Error() string {
	return "the file must hold named settings, and it holds " + e.kind
}

// What a YAML value is, in the words the refusals of a file that holds one at its top say it in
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

// Settings of the file as it is now and the order of their names, read again first when its version changed or the last read was of a
// file changed too lately to tell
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

// Names of the mapping under the key in a tree of settings, in the order the names of each mapping give, by the names on the way to it;
// none when the tree holds no mapping there
func orderIn(tree map[string]any, names map[string][]string, key keyPath) []string {
	var node any = tree
	var held []string
	for i, part := range key.parts {
		m, ok := node.(map[string]any)
		if !ok {
			return nil
		}
		name, ok := pickIn(m, part, key.match[i])
		if !ok {
			return nil
		}
		held, node = append(held, name), m[name]
	}
	m, _ := node.(map[string]any)
	return ordered(m, names[strings.Join(held, "\x00")])
}

// Names of the mapping in the order given, those the order lacks, such as names a << takes from another mapping, after them in order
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

// Reads the file under f.mu: a good read keeps a copy of it, a failed one falls back and is told. The same bytes the last good read parsed
// serve as they are, as while the file changed too lately for its version to tell it is read at each look
func (f *fileLayer) reread() {
	f.read = true
	f.seen, f.settled = fsx.Settled(f.path)
	data, err := os.ReadFile(f.path)
	// Other bytes than the last read found are told before the caller lets go of the lock and anything reads what they gave
	if !bytes.Equal(data, f.took) {
		defer f.core.freshened(f.core.profileOfFile(f.path))
	}
	f.took = data
	if errors.Is(err, fs.ErrNotExist) {
		f.tree, f.names, f.good, f.parsed = map[string]any{}, nil, true, nil
		return
	}
	if err == nil && f.parsed != nil && bytes.Equal(data, f.parsed) {
		f.tree, f.names = f.parsedTree, f.parsedNames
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
		Backup(f.path, Good, BackupKeep)
		return
	}
	f.broken(err)
}

// Falls back from a read that failed and tells the user once for this version of the file, keeping a copy of a broken one
func (f *fileLayer) broken(err error) {
	fallback := "last-known-good"
	if !f.good {
		fallback, f.tree, f.names = "defaults", map[string]any{}, nil
		if doc, tree := newestGood(f.path); tree != nil {
			f.tree, f.names, fallback = tree, orderOf(doc), "last-known-good-backup"
		}
	}
	f.warn(err, fallback)
}

// Tells once for this version of the file why it does not read or parse and what icebath does meanwhile, keeping a copy of a broken one
func (f *fileLayer) warn(err error, fallback string) {
	if !f.core.once("parse", f.path, version(f.path)) {
		return
	}
	message := parseFailure(f.path, err, fallback)
	if !osError(err) {
		if copied := Backup(f.path, Corrupt, BackupKeep); copied != "" {
			message += " A copy of the broken file was saved to " + copied + "."
		}
	}
	f.core.tell(fmt.Sprintf("⚠ %s\n  The error: %s.", message, details(err)), message+" The error: "+details(err)+".", f.path)
}

// The file as it is on disk now, under f.mu: its text, its document and the settings it holds. Nothing for a file that is not there, the
// refusal of one that does not read or parse rather than replacing it
func (f *fileLayer) onDisk() ([]byte, *yaml.Node, map[string]any, error) {
	data, err := os.ReadFile(f.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, &yaml.Node{}, map[string]any{}, nil
	case err != nil:
		return nil, nil, nil, refuseOverwrite(f.path, "can't be read", err, fixPerms)
	}
	doc, settings, err := parse(data)
	if shape, ok := errors.AsType[*shapeError](err); ok {
		f.warn(err, "refuse-write")
		return nil, nil, nil, refuseOverwrite(f.path, "must hold named settings, and it holds "+shape.kind, err, f.fixYAML())
	}
	if err != nil {
		f.warn(err, "refuse-write")
		return nil, nil, nil, refuseOverwrite(f.path, "has a formatting error", err, f.fixYAML())
	}
	return data, doc, settings, nil
}

func (f *fileLayer) writable() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, _, _, err := f.onDisk()
	return err
}

// Saves the value under the key in the file as it is on disk now, refusing a file that does not read or parse rather than replacing it
func (f *fileLayer) set(key keyPath, value any) error {
	return f.amend(keyPath{}, key, value, nil)
}

// Saves the value as set does while the file on disk keeps the table at within, writing nothing once that table is gone. Always for no
// within. The file is changed where the key is and kept as the user wrote it elsewhere, with every name the schema declares spelled as
// declared
func (f *fileLayer) amend(within, key keyPath, value any, declares *declared) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	text, doc, settings, err := f.onDisk()
	if err != nil {
		return err
	}
	if held, _ := lookup(settings, within); len(within.parts) > 0 && !isTable(held) {
		f.reread()
		return nil
	}
	empty := content(doc) == nil
	mapping := top(doc)
	declares.respell(mapping)
	if value == nil {
		if !remove(mapping, key) {
			f.reread()
			return nil
		}
	} else {
		place := declares.walk(key.parts)
		var fresh yaml.Node
		if err := fresh.Encode(place.canon(value)); err != nil {
			return err
		}
		put(mapping, key, &fresh, place)
	}
	settle(doc)
	data, err := render(doc, text, empty)
	if err != nil {
		return err
	}
	if err := fsx.Write(f.path, data, 0o600); err != nil {
		return err
	}
	f.reread()
	return nil
}

// Gives the entry under the key another name in the file as it is on disk now, in place: its place among the names beside it, its comments,
// its formatting, its anchor and every reference in it stay as the user wrote them, and so does the rest of the file. A file that does
// not read or parse is refused rather than replaced, and a key the file holds nothing under leaves it as it is
func (f *fileLayer) rename(key keyPath, to string, place *declared) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	text, doc, _, err := f.onDisk()
	if err != nil {
		return err
	}
	if content(doc) == nil {
		return nil
	}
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
	if err := fsx.Write(f.path, data, 0o600); err != nil {
		return err
	}
	f.reread()
	return nil
}

// Whether a value is a table of named values
func isTable(value any) bool {
	_, ok := value.(map[string]any)
	return ok
}

// fixYAML returns how to fix a config file that does not parse, with its good copies' full folder.
func (f *fileLayer) fixYAML() string {
	return fmt.Sprintf("Fix it in Settings files in /settings, or copy the newest good file from %s over config.yaml.",
		filepath.Clean(BackupsDir(f.path))+"/")
}

// Line a YAML error points at, and the same leading its text
var (
	yamlLine   = regexp.MustCompile(`line (\d+)`)
	yamlPrefix = regexp.MustCompile(`^(?:While parsing config: )?(?:yaml: )?(?:line \d+: )?`)
)

// Line the error points at, such as line 12, empty when it names none
func location(err error) string {
	if m := yamlLine.FindStringSubmatch(err.Error()); m != nil {
		return "line " + m[1]
	}
	return ""
}

// One line of what the error says, its YAML problem without the line it points at
func details(err error) string {
	return strs.Line(yamlPrefix.ReplaceAllString(err.Error(), ""))
}

// Whether the error is the system's rather than a parse failure
func osError(err error) bool {
	var pathErr *fs.PathError
	var linkErr *os.LinkError
	var sysErr *os.SyscallError
	var errno syscall.Errno
	return errors.As(err, &pathErr) || errors.As(err, &linkErr) || errors.As(err, &sysErr) || errors.As(err, &errno)
}

const fixPerms = "Fix the file's permissions, or move the file away."

func readFix(err error) string {
	if errors.Is(err, fs.ErrPermission) {
		return fixPerms
	}
	return "Try again, and check the file in Settings files in /settings if it keeps failing."
}

// What a user reads about a config file that does not read or parse: what icebath runs on meanwhile and how to fix it
func parseFailure(path string, err error, fallback string) string {
	meanwhile := map[string]string{
		"last-known-good":        "Until it is fixed, icebath uses the settings it had before the edit, so recent changes have no effect.",
		"last-known-good-backup": "Until it is fixed, icebath uses the last settings that worked, so recent changes have no effect.",
		"refuse-write":           "Nothing was saved, so the file is unchanged.",
	}[fallback]
	if meanwhile == "" {
		meanwhile = "Until it is fixed, icebath uses the default settings, so none of your saved settings have an effect."
	}
	if osError(err) {
		return fmt.Sprintf("Your settings file %s could not be read. %s %s", path, meanwhile, readFix(err))
	}
	at, fix := "", "the problem"
	if where := location(err); where != "" {
		at, fix = " at "+where, where
	}
	return fmt.Sprintf("Your settings file %s has a formatting error%s. %s Open it in Settings files in /settings and fix %s.",
		path, at, meanwhile, fix)
}

// Write that would replace a config file icebath can't read or parse, refused with how to fix the file
type RefusedError struct{ Message string }

func (e *RefusedError) Error() string { return e.Message }

func refuseOverwrite(path, reason string, err error, fix string) error {
	at := ""
	if where := location(err); where != "" {
		at = " at " + where
	}
	return &RefusedError{fmt.Sprintf("This change was not saved, because your settings file %s %s%s. %s The error: %s.", path, reason, at, fix, details(err))}
}
