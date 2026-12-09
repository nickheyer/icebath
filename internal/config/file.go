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
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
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
// teller once one is named, so it reaches the window of every profile, otherwise on the terminal. Both are masked as a log masks its
// records, as a parse error or a refusal can quote a line of the file, and a line of it can hold a secret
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
	// Why the last read served a fallback rather than the file, nil while the file reads and parses, and the fallback it served
	failed   error
	fallback Fallback
	// Newest good copy kept beside the file as the last read that needed it found it, parsed once and served while the copies kept stay
	spare *goodCopy
}

// Newest good copy of a config file that reads and parses, as one look at the copies kept found it: the stamp of the copies then, whether
// every one was settled (fsx.Settled), and the settings and the order of their names, none when no copy read
type goodCopy struct {
	stamp   string
	settled bool
	tree    map[string]any
	names   map[string][]string
}

// What the settings of a scope are served from while its file does not read or parse
type Fallback int

const (
	// The file as it is: no failure
	Fresh Fallback = iota
	// What the file held when it last parsed in this process
	LastGood
	// The newest good copy kept beside the file
	GoodCopy
	// Nothing: every setting of the scope reads its default
	Defaults
)

// What icebath runs on meanwhile, as a user reads it in the warning about a file that does not read or parse
func (f Fallback) meanwhile() string {
	switch f {
	case LastGood:
		return "Until it is fixed, icebath uses the settings it had before the edit, so recent changes have no effect."
	case GoodCopy:
		return "Until it is fixed, icebath uses the last settings that worked, so recent changes have no effect."
	}
	return "Until it is fixed, icebath uses the default settings, so none of your saved settings have an effect."
}

// What a refused write of a file that does not read or parse leaves, said where the fallback is said
const unsaved = "Nothing was saved, so the file is unchanged."

// Why the settings of a scope are served from a fallback rather than from their file, and which: the file, the error reading or parsing
// it gave, and the fallback
type ReadError struct {
	Path     string
	Err      error
	Fallback Fallback
}

// What a user reads about the file: that it could not be read or where it does not parse, what icebath runs on meanwhile and how to fix it
func (e *ReadError) Error() string {
	return parseFailure(e.Path, e.Err, e.Fallback.meanwhile())
}

func (e *ReadError) Unwrap() error { return e.Err }

// Why the settings every profile shares (global) or the profile's own are a fallback now, a *ReadError naming the file, the error and the
// fallback; nil while their file reads and parses, and for settings Remote Config serves. The file is looked at first, so the answer is for
// what it holds now: a file fixed, or one that reads again after a failure that passed, answers nil at once. The profile's own settings
// that Remote Config can't serve give why, its *remote.UnavailableError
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

// Why the settings of the scope the key is kept in are a fallback now, as Failed says it
func (c *Config) FailedFor(key string) error {
	return c.Failed(c.Global(key))
}

// Why the file serves a fallback as it is now, nil while it reads and parses
func (f *fileLayer) failure() error {
	f.current()
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.failed == nil {
		return nil
	}
	return &ReadError{Path: f.path, Err: f.failed, Fallback: f.fallback}
}

// Write refused because the profile it goes to is gone: its folder was deleted, as when the profile was, and the write would make it again
type GoneError struct{ Profile string }

func (e *GoneError) Error() string {
	return fmt.Sprintf("The profile %s is gone, so nothing was saved to it.", e.Profile)
}

// Profile every install has, whose folder the first write into it makes
const defaultProfile = "default"

// Why a write can't go to the file now: the folder of the named profile it is of is gone. The file every profile shares, and the default
// profile's, are made by the write
func (f *fileLayer) gone() error {
	name := f.core.profileOfFile(f.path)
	if name == "" || name == defaultProfile || fsx.IsDir(filepath.Dir(f.path)) {
		return nil
	}
	return &GoneError{Profile: name}
}

// Value a write keeps with every Null in it, at any depth, made nothing, the "no value" YAML and the plane write as null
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
	r := walked(tree, key)
	if !r.found {
		return nil
	}
	m, _ := r.node.(map[string]any)
	return ordered(m, names[strings.Join(r.names, "\x00")])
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
// serve as they are, as while the file changed too lately for its version to tell it is read at each look. A file the system could not
// read is read again at the next look, though its version stays: it is as it was, and a read that ran out of handles or met a file another
// program held may pass the next time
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
		backup(f.path, Good, BackupKeep, f.core.othersKept())
		return
	}
	if osError(err) {
		f.settled = false
	}
	f.broken(err)
}

// Falls back from a read that failed and tells the user once for this version of the file, keeping a copy of a broken one: what the file
// held when it last parsed in this process, otherwise the newest good copy kept beside it, otherwise nothing
func (f *fileLayer) broken(err error) {
	if !f.good {
		f.tree, f.names, f.fallback = map[string]any{}, nil, Defaults
		if spare := f.goodCopy(); spare.tree != nil {
			f.tree, f.names, f.fallback = spare.tree, spare.names, GoodCopy
		}
	} else {
		f.fallback = LastGood
	}
	f.failed = err
	f.warn(err, f.fallback.meanwhile())
}

// Newest good copy kept beside the file, under f.mu: the one the last look found while the copies kept stay as they were, so a file that
// keeps failing to read has its copy parsed once rather than at each look. Copies changed too lately to tell are looked at again
func (f *fileLayer) goodCopy() *goodCopy {
	stamp, settled := versions(Backups(f.path, Good)...)
	if spare := f.spare; spare != nil && spare.settled && settled && spare.stamp == stamp {
		return spare
	}
	spare := &goodCopy{stamp: stamp, settled: settled}
	if doc, tree := newestGood(f.path); tree != nil {
		spare.tree, spare.names = tree, orderOf(doc)
	}
	f.spare = spare
	return spare
}

// Tells once for this version of the file why it does not read or parse and what icebath does meanwhile, keeping a copy of a broken one
func (f *fileLayer) warn(err error, meanwhile string) {
	if !f.core.once("parse", f.path, version(f.path)) {
		return
	}
	message := parseFailure(f.path, err, meanwhile)
	if !osError(err) {
		if copied := backup(f.path, Corrupt, BackupKeep, f.core.othersKept()); copied != "" {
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
		return nil, nil, nil, refuseOverwrite(f.path, "can't be read", err, readFix(err))
	}
	doc, settings, err := parse(data)
	if shape, ok := errors.AsType[*shapeError](err); ok {
		f.warn(err, unsaved)
		return nil, nil, nil, refuseOverwrite(f.path, "must hold named settings, and it holds "+shape.kind, err, f.fixYAML())
	}
	if err != nil {
		f.warn(err, unsaved)
		return nil, nil, nil, refuseOverwrite(f.path, "has a formatting error", err, f.fixYAML())
	}
	return data, doc, settings, nil
}

// Text a config.yaml this write makes starts with: the example of its scope, every setting commented out at its default, so a file carries
// its guide whichever write made it. Nil when the guide can't be made, which leaves the file to start empty. Made before the file is taken
// for the write, as making it reads the settings, this file's among them
func (f *fileLayer) example() []byte {
	text, err := (&Config{core: f.core, profile: f.core.profileOfFile(f.path)}).Example(f == f.core.shared)
	if err != nil {
		log.Warn().Err(err).Str("path", f.path).Msg("The guide of a new settings file could not be made, so it starts empty")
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

// Saves the value under the key in the file as it is on disk now, refusing a file that does not read or parse rather than replacing it
func (f *fileLayer) set(key keyPath, value any) error {
	return f.amend(keyPath{}, key, value, nil)
}

// Saves the value as set does while the file on disk keeps the table at within, writing nothing once that table is gone. Always for no
// within. The file is changed where the key is and kept as the user wrote it elsewhere, with every name the schema declares spelled as
// declared, and Null kept as YAML's null, which no layer below the file fills. A file the write makes is the example of its scope with the
// key written into it, and a write into a named profile whose folder is gone is refused with a *GoneError rather than making the folder
// again. The file keeps its mode, without the bits others have on it unless someone other than icebath decides the modes; a new one is
// 0600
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
	// The key as the file holds it, a run of its parts the file holds as one name with dots taken as that name, so what is declared
	// there is found by the names the file holds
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
	declares.respell(mapping)
	if value == nil {
		if !remove(mapping, key) {
			f.reread()
			return nil
		}
	} else {
		place := declares.walk(key.parts)
		var fresh yaml.Node
		if err := fresh.Encode(place.canon(nulled(value))); err != nil {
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

// Rewrite writes the text as the whole of a config.yaml of the profile, the one every profile shares (global) or its own, as an edit of
// the file by hand: under the locks every other write of the file takes, refused while this run leaves the settings files out and for a
// named profile whose folder is gone, which the write would make again. The file keeps its mode, a new one is 0600, and it is read again.
// With fresh, a file that is there already is left as it is. Whether the text was written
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
		return false, errors.New("Remote Config keeps the settings of this profile, so there is no config.yaml to write.")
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

// Gives the entry under the key another name in the file as it is on disk now, in place: its place among the names beside it, its comments,
// its formatting, its anchor and every reference in it stay as the user wrote them, and so does the rest of the file. A file that does
// not read or parse is refused rather than replaced, and a key the file holds nothing under leaves it as it is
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

// Whether a value is a table of named values
func isTable(value any) bool {
	_, ok := value.(map[string]any)
	return ok
}

// fixYAML returns how to fix a config file that does not parse, with its good copies' full folder.
func (f *fileLayer) fixYAML() string {
	return fmt.Sprintf("Fix it in Settings files in /settings and run the Config files check in /doctor, or copy the newest good file "+
		"from %s over config.yaml.", filepath.Clean(BackupsDir(f.path))+"/")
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

// How to get past a file the system could not read: its permissions for a refusal of them, otherwise another try, as a read that ran out
// of handles or met a file another program held passes later, with the checks to run when it does not
func readFix(err error) string {
	if errors.Is(err, fs.ErrPermission) {
		return fixPerms
	}
	return "Try again, and run the checks in /doctor if it keeps failing."
}

// What a user reads about a config file that does not read or parse: what icebath runs on meanwhile and how to fix it, a file the system
// could not read told apart from one that does not parse, which another try does not fix
func parseFailure(path string, err error, meanwhile string) string {
	if osError(err) {
		return fmt.Sprintf("Your settings file %s could not be read. %s %s", path, meanwhile, readFix(err))
	}
	at, fix := "", "the problem"
	if where := location(err); where != "" {
		at, fix = " at "+where, where
	}
	return fmt.Sprintf("Your settings file %s has a formatting error%s. %s Open it in Settings files in /settings, fix %s, then run the "+
		"Config files check in /doctor.", path, at, meanwhile, fix)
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
