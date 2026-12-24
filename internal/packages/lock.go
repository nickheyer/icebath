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
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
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

// lockDocument acquires an exclusive cross-process file lock for a state JSON document, waiting for it until ctx ends.
func lockDocument(ctx context.Context, path string) (func(), error) {
	return fsx.Lock(ctx, filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".lock"), -1)
}

// save writes modified pins to lock.json under a file lock, failing with StaleError on concurrent edits. Every holder of that lock
// keeps it only while it reads and writes the file, so the wait is short and ignores the end of the run.
func (l *lockfile) save() error {
	release, err := lockDocument(context.Background(), l.path)
	if err != nil {
		return err
	}
	defer release()
	current := readPins(l.path)
	updated := maps.Clone(current)
	for _, name := range slices.Sorted(maps.Keys(l.touched)) {
		intended, kept := l.user[name]
		if now, ok := current[name]; ok && !reflect.DeepEqual(now, l.base[name]) && !reflect.DeepEqual(now, intended) {
			return &StaleError{Message: fmt.Sprintf("Another icebath process changed the %s pin meanwhile. Try again.", name)}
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

// fact records the installed store entry, version, environment, and tree digest for a package. Every icebath installation on the
// machine shares one store, so the top-level row is the last writer's selection and Previous holds the entries other installations
// still pin. Each row names the installations that pinned it.
type fact struct {
	Entry     string   `json:"entry"`
	Version   string   `json:"version"`
	Env       Env      `json:"env"`
	Target    string   `json:"target,omitempty"`
	Artifacts []string `json:"artifacts,omitempty"`
	Digest    string   `json:"digest,omitempty"`
	// Installation IDs that pinned this row.
	Owners []string `json:"owners,omitempty"`
	// Rows other installations still pin, only on the selected row.
	Previous []fact `json:"previous,omitempty"`
}

// row returns the fact without its history.
func (f fact) row() fact {
	f.Previous = nil
	return f
}

// owner returns the ID of the icebath installation recording pins, and records that installation in the store (stateDir) so its pins
// outlive this process.
func owner(stateDir string) string {
	in := installation()
	if in.ID == "" {
		return ""
	}
	path := filepath.Join(stateDir, ".installs", in.ID)
	if data, err := os.ReadFile(path); err == nil && string(data) == in.Program {
		now := time.Now()
		_ = os.Chtimes(path, now, now)
		return in.ID
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err == nil {
		_ = fsx.Write(path, []byte(in.Program), 0o644)
	}
	return in.ID
}

// installRetention is how long an installation's record keeps its pins after this process last saw its binary. Another container or
// mount sharing the store may run a binary this process cannot see, and it touches its record whenever it uses the store, so only a
// record nobody has touched for this long and whose binary is gone proves the installation deleted.
const installRetention = 30 * 24 * time.Hour

// alive reports whether the installation id recorded under stateDir may still exist: its binary is where it was recorded, or its
// record was touched within installRetention.
func alive(stateDir, id string) bool {
	path := filepath.Join(stateDir, ".installs", id)
	st, err := os.Stat(path)
	if err != nil {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		// A record that exists but cannot be read proves nothing, so its pins stay.
		return true
	}
	program := strings.TrimSpace(string(data))
	return program != "" && fsx.IsFile(program) || time.Since(st.ModTime()) < installRetention
}

// sweepInstalls deletes the records of installations proven gone (see alive), so their pins can be released and the records do not
// pile up. It returns how many records it deleted.
func sweepInstalls(stateDir string) int {
	dir := filepath.Join(stateDir, ".installs")
	items, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	swept := 0
	for _, item := range items {
		if item.IsDir() || alive(stateDir, item.Name()) {
			continue
		}
		if os.Remove(filepath.Join(dir, item.Name())) == nil {
			swept++
		}
	}
	return swept
}

// withHistory keeps other installations' pins beside the new selection and drops this installation's superseded one, so its own
// upgrade leaves no history behind. A row with no owners cannot prove any installation still pins it, so it is dropped.
func withHistory(got fact, old *fact, self string) fact {
	got = got.row()
	got.Owners = nil
	if self != "" {
		got.Owners = []string{self}
	}
	var rows []fact
	if old != nil && old.Entry != "" {
		rows = append([]fact{old.row()}, old.Previous...)
	}
	var history []fact
	seen := map[string]bool{}
	for _, row := range rows {
		if row.Entry == "" {
			continue
		}
		if row.Entry == got.Entry {
			for _, o := range row.Owners {
				if !slices.Contains(got.Owners, o) {
					got.Owners = append(got.Owners, o)
				}
			}
			continue
		}
		claims := slices.DeleteFunc(slices.Clone(row.Owners), func(o string) bool { return o == self })
		if len(claims) == 0 || seen[row.Entry] {
			continue
		}
		seen[row.Entry] = true
		row.Owners = claims
		history = append(history, row.row())
	}
	got.Previous = history
	return got
}

// facts stores the persisted package installation records for a store.
type facts struct {
	path     string
	packages map[string]fact
	// Installation ID recorded as the owner of new pins, and the state directory holding installation records.
	self, state string
}

// readFacts loads facts.json from root. When strict is true, corrupt files return an error.
func readFacts(root string, strict bool) (*facts, error) {
	f := &facts{path: filepath.Join(root, "facts.json"), state: root}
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
			return fmt.Errorf("Could not read the installed program record %s. Delete it, then run /programs install to rebuild it.", f.path)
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

// record merges a package fact into facts.json as the selection, keeping the pins other installations still claim.
func (f *facts) record(name string, got fact, root string) error {
	got.Env = got.Env.replace(root, storeToken)
	if err := f.reload(true); err != nil {
		return err
	}
	var old *fact
	if previous, ok := f.packages[name]; ok {
		old = &previous
	}
	self := f.self
	if self == "" && f.state != "" {
		self = owner(f.state)
	}
	f.packages[name] = withHistory(got, old, self)
	return writeJSON(f.path, map[string]any{"schema": lockSchema, "packages": f.packages})
}

// variants returns the selected row for name followed by the rows other installations still pin.
func (f *facts) variants(name string) []fact {
	got, ok := f.packages[name]
	if !ok || got.Entry == "" {
		return nil
	}
	return append([]fact{got.row()}, got.Previous...)
}

// view returns facts in which row is name's selection, without changing the shared file.
func (f *facts) view(name string, row fact) *facts {
	out := &facts{path: f.path, packages: maps.Clone(f.packages), self: f.self, state: f.state}
	row.Previous = f.packages[name].Previous
	out.packages[name] = row
	return out
}

// pinned returns facts whose selection for name is the row matching version and identity: the selection itself when it matches,
// else the first row another installation keeps that does, else f unchanged.
func (f *facts) pinned(name string, version *string, id *identity) *facts {
	if f.matches(name, version, id) {
		return f
	}
	rows := f.variants(name)
	for _, row := range rows[min(1, len(rows)):] {
		if candidate := f.view(name, row); candidate.matches(name, version, id) {
			return candidate
		}
	}
	return f
}

// release drops installation self's claim on name's rows. A row no other installation claims leaves, and the first remaining row
// becomes the selection. Rows written without owners belong to nobody and leave too.
func (f *facts) release(name, self string) error {
	if err := f.reload(true); err != nil {
		return err
	}
	var kept []fact
	for _, row := range f.variants(name) {
		row.Owners = slices.DeleteFunc(slices.Clone(row.Owners), func(o string) bool { return o == self })
		if len(row.Owners) > 0 {
			kept = append(kept, row)
		}
	}
	if len(kept) == 0 {
		delete(f.packages, name)
	} else {
		selected := kept[0]
		selected.Previous = kept[1:]
		f.packages[name] = selected
	}
	return writeJSON(f.path, map[string]any{"schema": lockSchema, "packages": f.packages})
}

// dropDead forgets rows live rejects, so cleaning reclaims their entries. A dead selection gives way to the first live row in its
// history, and a program left with no live row loses its fact.
func (f *facts) dropDead(live func(name string, row fact) bool) error {
	if err := f.reload(true); err != nil {
		return err
	}
	changed := false
	for name := range f.packages {
		rows := f.variants(name)
		kept := slices.DeleteFunc(slices.Clone(rows), func(row fact) bool { return !live(name, row) })
		if len(kept) == len(rows) {
			continue
		}
		changed = true
		if len(kept) == 0 {
			delete(f.packages, name)
			continue
		}
		selected := kept[0]
		selected.Previous = kept[1:]
		f.packages[name] = selected
	}
	if !changed {
		return nil
	}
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

// entries returns the set of store entry directory names referenced by facts, including the pins other installations keep.
func (f *facts) entries() map[string]bool {
	out := map[string]bool{}
	for name := range f.packages {
		for _, row := range f.variants(name) {
			out[row.Entry] = true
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
