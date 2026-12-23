package runner

import (
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	runnerconfig "github.com/lotekrelay/icebath/v2/internal/runner/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Record is the persisted state of a live or completed run inside a profile directory.
type Record struct {
	ID      string `json:"id"`
	Source  string `json:"source"`
	Origin  string `json:"origin,omitempty"`
	Profile string `json:"profile"`
	Title   string `json:"title,omitempty"`
	State   string `json:"state"`
	Deliver string `json:"deliver,omitempty"`
	// Session is the active or final session ID, or empty if none was created.
	Session string    `json:"session,omitempty"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended,omitzero"`
	Reply   Reply     `json:"reply"`
	Sent    []Sending `json:"sent,omitempty"`
	// PID and Owner identify the process running an active run.
	PID   int    `json:"pid,omitempty"`
	Owner string `json:"owner,omitempty"`
	// Attempt is the 1-based attempt number for this run.
	Attempt int `json:"attempt,omitempty"`
	// Asked stores the serializable request fields for recovery if the run is interrupted.
	Asked *asked `json:"asked,omitempty"`
}

// Live run file extensions for the JSON state, instance lock, and remote stop marker.
const (
	recordExt = ".json"
	lockExt   = ".lock"
	stopExt   = ".stop"
)

// folder returns the runs directory for profile.
func (r *Runner) folder(profile string) string {
	return filepath.Join(r.config.ProfileDir(profile), "runs")
}

// livePath returns the path for an active run file with extension ext.
func (r *Runner) livePath(profile, id, ext string) string {
	return filepath.Join(r.folder(profile), "live", id+ext)
}

// endedPath returns the path for a completed run record.
func (r *Runner) endedPath(profile, id string) string {
	return filepath.Join(r.folder(profile), id+recordExt)
}

// Record returns a snapshot of run under r.mu.
func (r *Runner) Record(run *Run) Record {
	session := run.Current()
	r.mu.Lock()
	defer r.mu.Unlock()
	out := Record{ID: run.ID, Source: run.Source, Origin: run.Origin, Profile: run.Profile, Title: run.Title, State: run.State,
		Deliver: run.Deliver, Session: cmp.Or(run.Reply.Session, session), Started: run.Started, Ended: run.Ended, Reply: run.Reply,
		PID: os.Getpid(), Owner: r.services.own(), Attempt: max(run.Attempt, 1)}
	if !run.Ended.IsZero() {
		out.PID = 0
	}
	for _, sending := range run.Sent {
		out.Sent = append(out.Sent, *sending)
	}
	return out
}

// save writes run to disk in the live or ended directory. Serialization under run.saving prevents delivery retries from overwriting newer
// state with an older snapshot.
func (r *Runner) save(run *Run) {
	run.saving.Lock()
	defer run.saving.Unlock()
	record := r.Record(run)
	data, err := json.Marshal(record)
	if record.Ended.IsZero() {
		// Include the serializable request in live records so interrupted runs can be recovered.
		data, err = liveRecord(record, run)
	}
	if err != nil {
		return
	}
	// Skip saving if the profile was deleted mid-run so we do not recreate its directory.
	if !r.config.Exists(record.Profile) {
		log.Debug().Str("run", record.ID).Str("profile", record.Profile).Msg("Skipped saving run for removed profile")
		return
	}
	path := r.endedPath(record.Profile, record.ID)
	switch {
	case record.Ended.IsZero():
		path = r.livePath(record.Profile, record.ID, recordExt)
	case run.kept && !fsx.IsFile(path):
		// Skip re-saving if the record was already pruned from history.
		return
	}
	// Followers are told last, once the cached reading of the record is forgotten, so what they read again is what was written.
	defer r.moves.tell()
	defer r.readings.forget(path)
	if err := fsx.Write(path, data, 0o600); err != nil {
		log.Warn().Str("run", record.ID).Str("profile", record.Profile).Err(err).Msg("Failed to save run record")
		return
	}
	if !record.Ended.IsZero() {
		run.kept = true
		// Preserve the run end timestamp as mtime so history trimming stays ordered across delivery updates.
		os.Chtimes(path, time.Time{}, record.Ended)
	}
}

// ended removes the live record, stop marker, and instance lock once a run finishes.
func (r *Runner) ended(run *Run) {
	os.Remove(r.livePath(run.Profile, run.ID, recordExt))
	os.Remove(r.livePath(run.Profile, run.ID, stopExt))
	if run.held != nil {
		os.Remove(r.livePath(run.Profile, run.ID, lockExt))
		run.held()
		run.held = nil
	}
}

// trim removes the oldest completed run files beyond the profile's configured history limit.
func (r *Runner) trim(cfg *config.Config) {
	kept := cfg.GetInt(runnerconfig.Kept)
	for i, file := range r.endedFiles(cfg.Profile()) {
		if i >= kept {
			os.Remove(file.path)
		}
	}
}

// endedFiles returns completed run files for profile sorted newest first by mtime.
func (r *Runner) endedFiles(profile string) []recordFile {
	folder := r.folder(profile)
	matches, _ := filepath.Glob(filepath.Join(folder, "*"+recordExt))
	files := make([]recordFile, 0, len(matches))
	for _, path := range matches {
		if seen, ok := factsOf(path); ok {
			files = append(files, recordFile{folder: folder, path: path, facts: seen})
		}
	}
	slices.SortFunc(files, func(a, b recordFile) int {
		if c := b.facts.modified.Compare(a.facts.modified); c != 0 {
			return c
		}
		return strings.Compare(b.path, a.path)
	})
	return files
}

// Recent returns up to the profile's configured history limit of completed runs across all processes, newest first.
func (r *Runner) Recent(profile string) []Record {
	if profile == "" {
		return nil
	}
	cfg := r.Settings(profile)
	kept := cfg.GetInt(runnerconfig.Kept)
	files := r.endedFiles(cfg.Profile())
	var out []Record
	read := 0
	for _, file := range files {
		if len(out) >= kept {
			break
		}
		read++
		if record, ok := r.readings.record(file); ok {
			out = append(out, record)
		}
	}
	// Evict cached entries beyond the visible history window.
	r.readings.prune(r.folder(cfg.Profile()), files[:read])
	slices.SortStableFunc(out, func(a, b Record) int { return b.Ended.Compare(a.Ended) })
	// Overlay live delivery queue status onto the cached records.
	r.overlay(cfg.Profile(), out)
	return out
}

// facts records file metadata used to detect changes before reusing cached run records.
type facts struct {
	version  string
	settled  bool
	modified time.Time
}

// recordFile pairs a run record path with its folder and stat metadata.
type recordFile struct {
	folder, path string
	facts        facts
}

// reading caches a parsed run record alongside the file facts when it was read.
type reading struct {
	file   recordFile
	record Record
	ok     bool
}

// holds reports whether the cached reading is still valid for now.
func (k reading) holds(now recordFile) bool {
	return k.file.facts.settled && k.file.facts.version == now.facts.version
}

// keptFolders caps the number of profile run folders retained in the in-memory cache.
const keptFolders = 64

// readings caches parsed run records per folder, guarded by mu.
type readings struct {
	mu      sync.Mutex
	folders map[string]*shelf
}

// shelf stores cached run records for one folder and its last access timestamp.
type shelf struct {
	files map[string]reading
	used  time.Time
}

// shelfOf returns or creates the cache shelf for folder, evicting the least recently used folder if over capacity. Caller must hold k.mu.
func (k *readings) shelfOf(folder string) *shelf {
	if k.folders == nil {
		k.folders = map[string]*shelf{}
	}
	held := k.folders[folder]
	if held == nil {
		if len(k.folders) >= keptFolders {
			oldest := ""
			for name, other := range k.folders {
				if oldest == "" || other.used.Before(k.folders[oldest].used) {
					oldest = name
				}
			}
			delete(k.folders, oldest)
		}
		held = &shelf{files: map[string]reading{}}
		k.folders[folder] = held
	}
	held.used = time.Now()
	return held
}

// record returns a cloned Record for file, re-reading from disk only if the cached version is stale or missing.
func (k *readings) record(file recordFile) (Record, bool) {
	k.mu.Lock()
	kept, found := k.shelfOf(file.folder).files[file.path]
	k.mu.Unlock()
	if !found || !kept.holds(file) {
		kept = reading{file: file}
		kept.record, kept.ok = readRecord(file.path)
		k.mu.Lock()
		k.shelfOf(file.folder).files[file.path] = kept
		k.mu.Unlock()
	}
	if !kept.ok {
		return Record{}, false
	}
	record := kept.record
	record.Sent = slices.Clone(record.Sent)
	return record, true
}

// prune drops cached entries for folder not present in listed.
func (k *readings) prune(folder string, listed []recordFile) {
	k.mu.Lock()
	defer k.mu.Unlock()
	held := k.folders[folder]
	if held == nil {
		return
	}
	present := make(map[string]bool, len(listed))
	for _, file := range listed {
		present[file.path] = true
	}
	for path := range held.files {
		if !present[path] {
			delete(held.files, path)
		}
	}
}

// forget invalidates the cached entry for path.
func (k *readings) forget(path string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if held := k.folders[filepath.Dir(path)]; held != nil {
		delete(held.files, path)
	}
}

// readRecord reads and validates a run record file, verifying that record.ID matches the file name.
func readRecord(path string) (Record, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Record{}, false
	}
	var record Record
	if json.Unmarshal(data, &record) != nil || record.ID == "" || record.ID != strings.TrimSuffix(filepath.Base(path), recordExt) {
		return Record{}, false
	}
	return record, true
}

// elsewhere returns active or interrupted runs for profile belonging to other processes, oldest first.
func (r *Runner) elsewhere(profile string) []Record {
	folder := filepath.Join(r.folder(profile), "live")
	matches, _ := filepath.Glob(filepath.Join(folder, "*"+recordExt))
	var out []Record
	var listed []recordFile
	for _, path := range matches {
		// Skip runs owned by this runner instance without reading their files.
		r.mu.Lock()
		_, own := r.live[strings.TrimSuffix(filepath.Base(path), recordExt)]
		r.mu.Unlock()
		if own {
			continue
		}
		seen, ok := factsOf(path)
		if !ok {
			continue
		}
		file := recordFile{folder: folder, path: path, facts: seen}
		listed = append(listed, file)
		record, ok := r.readings.record(file)
		if !ok {
			continue
		}
		lock := r.livePath(profile, record.ID, lockExt)
		release, free, err := fsx.TryLock(lock)
		if err != nil {
			continue
		}
		if !free {
			// Skip records from this same PID that are still finishing cleanup.
			if record.PID != os.Getpid() {
				out = append(out, record)
			}
			continue
		}
		// Lock is free: either the run saved its ended receipt and exited before cleanup, or it exited mid-run and awaits recovery.
		if !fsx.Exists(path) {
			os.Remove(lock)
			release()
			continue
		}
		release()
		r.nudge()
		if !fsx.IsFile(r.endedPath(profile, record.ID)) {
			record.State = Left
			out = append(out, record)
		}
	}
	r.readings.prune(folder, listed)
	slices.SortFunc(out, func(a, b Record) int { return a.Started.Compare(b.Started) })
	return out
}

// stopKept is how long a stop marker whose run left no live record is kept before a later stop request prunes it. A run killed before
// it could clean up leaves its marker behind, and only the run it names can ever read it.
const stopKept = 24 * time.Hour

// ask writes the stop marker for a run executing in another process. A run already asked to stop keeps the first reason, because it may
// already have reported it, and the first request is the one that says why someone acted. Stale markers are pruned on the way.
func (r *Runner) ask(profile, id, why string) error {
	defer r.pruneStops(profile)
	path := r.livePath(profile, id, stopExt)
	if fsx.Exists(path) {
		return nil
	}
	return publishFirst(path, []byte(why))
}

// publishFirst creates path holding data unless path already exists. The data is written to a private temporary file and published with
// a hard link, so overlapping requests never share a temporary file and a reader never sees half a reason. A file system without hard
// links falls back to an exclusive create, where a reader racing the write sees an empty marker, which still reads as a stop.
func publishFirst(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if closed := tmp.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return err
	}
	switch err := os.Link(tmp.Name(), path); {
	case err == nil, errors.Is(err, fs.ErrExist):
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if closed := f.Close(); err == nil {
		err = closed
	}
	return err
}

// pruneStops removes the profile's stop markers that outlived stopKept without a live record of the run they name.
func (r *Runner) pruneStops(profile string) {
	folder := filepath.Join(r.folder(profile), "live")
	markers, _ := filepath.Glob(filepath.Join(folder, "*"+stopExt))
	cut := time.Now().Add(-stopKept)
	for _, path := range markers {
		id := strings.TrimSuffix(filepath.Base(path), stopExt)
		info, err := os.Stat(path)
		if err != nil || !info.ModTime().Before(cut) || fsx.Exists(filepath.Join(folder, id+recordExt)) {
			continue
		}
		os.Remove(path)
	}
}

// maxWhy caps the number of bytes read from a remote stop marker file.
const maxWhy = 4 << 10

// asked checks whether a remote stop marker exists for run id and returns its reason.
func (r *Runner) asked(profile, id string) (string, bool) {
	f, err := os.Open(r.livePath(profile, id, stopExt))
	if err != nil {
		return "", false
	}
	defer f.Close()
	data, _ := io.ReadAll(io.LimitReader(f, maxWhy))
	return cmp.Or(strings.TrimSpace(strings.ToValidUTF8(string(data), "")), "The run was stopped."), true
}

// runsElsewhere reports whether another icebath process has active runs for profile.
func (r *Runner) runsElsewhere(profile string) bool {
	return len(r.elsewhere(profile)) > 0
}
