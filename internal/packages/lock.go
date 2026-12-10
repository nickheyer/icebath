package packages

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Schema version for lock.json and facts.json.
const lockSchema = 1

// Placeholder token for the store root inside persisted environment variables.
const storeToken = "{{store}}"

// lockfile combines built-in package pins with user overrides from lock.json.
type lockfile struct {
	// Path to lock.json.
	path string
	// Effective pins keyed by package name.
	pins map[string]Pin
	// User pin overrides loaded from disk and keys modified in memory.
	user    map[string]Pin
	base    map[string]Pin
	touched map[string]bool
}

// lock loads the effective lockfile combining built-in pins with user overrides.
func (h *Packages) lock() *lockfile {
	l := &lockfile{path: filepath.Join(h.stateDir(), "lock.json"), pins: map[string]Pin{}, touched: map[string]bool{}}
	byName, _ := h.index()
	for name, p := range byName {
		if p.Pin.Version != "" {
			l.pins[name] = p.Pin
		}
	}
	l.user = readPins(l.path)
	l.base = maps.Clone(l.user)
	for name, pin := range l.user {
		if _, declared := byName[name]; declared {
			l.pins[name] = pin
		}
	}
	return l
}

// Memoized user pins from lock.json.
var keptPins kept[map[string]Pin]

// readPins loads user pins from path, backing up corrupt files and returning an empty map on error.
func readPins(path string) map[string]Pin {
	pins, err := keptPins.of(path, func() (map[string]Pin, error) {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var doc struct {
			Schema   int            `json:"schema"`
			Packages map[string]Pin `json:"packages"`
		}
		if json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &doc) != nil || doc.Schema != lockSchema {
			if len(bytes.TrimSpace(data)) > 0 {
				_ = os.WriteFile(strings.TrimSuffix(path, filepath.Ext(path))+".corrupt", data, 0o666)
			}
			return map[string]Pin{}, nil
		}
		return doc.Packages, nil
	})
	if err != nil || pins == nil {
		return map[string]Pin{}
	}
	return maps.Clone(pins)
}

// version returns the pinned version for name, or false if unpinned.
func (l *lockfile) version(name string) (string, bool) {
	p, ok := l.pins[name]
	return p.Version, ok && p.Version != ""
}

// artifacts returns the pinned archives for name on target in extraction order.
func (l *lockfile) artifacts(name, target string) Archives {
	return l.pins[name].For(target)
}

// names returns sorted names of all pinned packages.
func (l *lockfile) names() []string {
	return slices.Sorted(maps.Keys(l.pins))
}

// set records an updated pin in memory for persistence by save.
func (l *lockfile) set(name, version string, artifacts map[string]Archives) {
	pin := Pin{Version: version, Artifacts: maps.Clone(artifacts)}
	l.pins[name], l.user[name] = pin, pin
	l.touched[name] = true
}

// reset removes the user override for name, restoring declared if present.
func (l *lockfile) reset(name string, declared Pin) {
	delete(l.user, name)
	if declared.Version != "" {
		l.pins[name] = declared
	} else {
		delete(l.pins, name)
	}
	l.touched[name] = true
}

// StaleError reports a concurrent modification conflict when saving lock.json.
type StaleError struct{ Message string }

func (e *StaleError) Error() string { return e.Message }

// lockDocument acquires an exclusive cross-process file lock for a state JSON document.
func lockDocument(path string) (func(), error) {
	return fsx.Lock(context.Background(), filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".lock"), -1)
}

// save writes modified pins to lock.json under a file lock, failing with StaleError on concurrent edits.
func (l *lockfile) save() error {
	release, err := lockDocument(l.path)
	if err != nil {
		return err
	}
	defer release()
	current := readPins(l.path)
	updated := maps.Clone(current)
	for _, name := range slices.Sorted(maps.Keys(l.touched)) {
		intended, kept := l.user[name]
		if now, ok := current[name]; ok && !reflect.DeepEqual(now, l.base[name]) && !reflect.DeepEqual(now, intended) {
			return &StaleError{Message: fmt.Sprintf("Another icebath process modified the %s pin; retry the operation.", name)}
		}
		if kept {
			updated[name] = intended
		} else {
			delete(updated, name)
		}
	}
	if err := writeJSON(l.path, map[string]any{"schema": lockSchema, "packages": updated}); err != nil {
		return err
	}
	l.user, l.base = updated, maps.Clone(updated)
	for name := range l.touched {
		if pin, ok := updated[name]; ok {
			l.pins[name] = pin
		}
	}
	clear(l.touched)
	return nil
}

// writeJSON atomically writes doc as formatted JSON with unescaped HTML.
func writeJSON(path string, doc any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return err
	}
	return fsx.Write(path, buf.Bytes(), 0o600)
}

// fact records the installed store entry, version, environment, and tree digest for a package.
type fact struct {
	Entry     string   `json:"entry"`
	Version   string   `json:"version"`
	Env       Env      `json:"env"`
	Target    string   `json:"target,omitempty"`
	Artifacts []string `json:"artifacts,omitempty"`
	Digest    string   `json:"digest,omitempty"`
}

// facts stores the persisted package installation records for a store.
type facts struct {
	path     string
	packages map[string]fact
}

// readFacts loads facts.json from root; when strict is true, corrupt files return an error.
func readFacts(root string, strict bool) (*facts, error) {
	f := &facts{path: filepath.Join(root, "facts.json")}
	return f, f.reload(strict)
}

// factsFile represents parsed facts.json data or raw corrupt bytes.
type factsFile struct {
	packages map[string]fact
	damaged  bool
	data     []byte
}

// Memoized facts.json entries.
var keptFacts kept[factsFile]

func (f *facts) reload(strict bool) error {
	f.packages = map[string]fact{}
	read, err := keptFacts.of(f.path, func() (factsFile, error) {
		data, err := os.ReadFile(f.path)
		if err != nil {
			return factsFile{}, err
		}
		var doc struct {
			Schema   int             `json:"schema"`
			Packages map[string]fact `json:"packages"`
		}
		if json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &doc) != nil || doc.Schema != lockSchema {
			return factsFile{damaged: true, data: data}, nil
		}
		return factsFile{packages: doc.Packages}, nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		if strict {
			return err
		}
		return nil
	}
	if read.damaged {
		if strict {
			return fmt.Errorf("could not read installed program record %s; delete it and run Install in /programs to rebuild", f.path)
		}
		if len(bytes.TrimSpace(read.data)) > 0 {
			_ = os.WriteFile(strings.TrimSuffix(f.path, ".json")+".corrupt", read.data, 0o666)
		}
		return nil
	}
	if read.packages != nil {
		f.packages = maps.Clone(read.packages)
	}
	return nil
}

func (f *facts) get(name string) (fact, bool) {
	got, ok := f.packages[name]
	return got, ok
}

// installed reports whether name has a matching entry directory on disk.
func (f *facts) installed(name, root string, version *string, identity *identity) bool {
	if !f.matches(name, version, identity) {
		return false
	}
	_, err := os.Stat(filepath.Join(root, f.packages[name].Entry))
	return err == nil
}

// matches reports whether name's recorded fact matches the expected version and target/artifact identity.
func (f *facts) matches(name string, version *string, identity *identity) bool {
	got, ok := f.packages[name]
	if !ok || got.Entry == "" {
		return false
	}
	if version != nil && got.Version != *version {
		return false
	}
	return identity == nil || got.Target == identity.target && slices.Equal(got.Artifacts, identity.digests)
}

// env returns the package's recorded environment with storeToken expanded to root.
func (f *facts) env(name, root string) Env {
	return f.packages[name].Env.replace(storeToken, root)
}

// record merges and writes a package fact to facts.json.
func (f *facts) record(name string, got fact, root string) error {
	got.Env = got.Env.replace(root, storeToken)
	if err := f.reload(true); err != nil {
		return err
	}
	f.packages[name] = got
	return writeJSON(f.path, map[string]any{"schema": lockSchema, "packages": f.packages})
}

// forget removes facts for packages where keep returns false.
func (f *facts) forget(keep func(name string) bool) error {
	if err := f.reload(true); err != nil {
		return err
	}
	dropped := false
	for name := range f.packages {
		if !keep(name) {
			delete(f.packages, name)
			dropped = true
		}
	}
	if !dropped {
		return nil
	}
	return writeJSON(f.path, map[string]any{"schema": lockSchema, "packages": f.packages})
}

// entries returns the set of active store entry directory names referenced by facts.
func (f *facts) entries() map[string]bool {
	out := map[string]bool{}
	for _, got := range f.packages {
		if got.Entry != "" {
			out[got.Entry] = true
		}
	}
	return out
}

// identity identifies the expected target and artifact SHA-256 digests for a pin.
type identity struct {
	target  string
	digests []string
}

func (l *lockfile) identity(name, target string) *identity {
	artifacts := l.artifacts(name, target)
	if len(artifacts) == 0 {
		return nil
	}
	id := &identity{target: target}
	for _, a := range artifacts {
		id.digests = append(id.digests, a.SHA256)
	}
	return id
}
