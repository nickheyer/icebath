package runner

import (
	"cmp"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	runnerconfig "github.com/nickheyer/icebath/v2/internal/runner/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// A run as every icebath sees it: kept in the profile's folder while it goes on, so another icebath lists and stops it, and once it ended,
// so the runs of a profile outlive the icebath that ran them
type Record struct {
	ID      string `json:"id"`
	Source  string `json:"source"`
	Origin  string `json:"origin,omitempty"`
	Profile string `json:"profile"`
	Title   string `json:"title,omitempty"`
	State   string `json:"state"`
	Deliver string `json:"deliver,omitempty"`
	// Session the run is in, empty before one is made
	Session string    `json:"session,omitempty"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended,omitzero"`
	Reply   Reply     `json:"reply"`
	Sent    []Sending `json:"sent,omitempty"`
	// Process of this computer that runs it while it goes on, and the id of its icebath
	PID   int    `json:"pid,omitempty"`
	Owner string `json:"owner,omitempty"`
	// Its number among the attempts of the run, 1 for the first
	Attempt int `json:"attempt,omitempty"`
	// What was asked of it, which its live record keeps for an icebath that takes it up after a stop
	Asked *asked `json:"asked,omitempty"`
}

// Ends of the files of a run going on: what it is, the lock its icebath holds while it runs, and what another icebath asks of it
const (
	recordExt = ".json"
	lockExt   = ".lock"
	stopExt   = ".stop"
)

// Folder of the profile its runs are kept in: those that ended, those going on, the places of its limit and the claim on its schedules
func (r *Runner) folder(profile string) string {
	return filepath.Join(r.config.ProfileDir(profile), "runs")
}

// File of a run of the profile going on, by its end
func (r *Runner) livePath(profile, id, ext string) string {
	return filepath.Join(r.folder(profile), "live", id+ext)
}

// File of a run of the profile that ended
func (r *Runner) endedPath(profile, id string) string {
	return filepath.Join(r.folder(profile), id+recordExt)
}

// The run as it stands, copied under the host's lock
func (r *Runner) Record(run *Run) Record {
	session := run.Current()
	r.mu.Lock()
	defer r.mu.Unlock()
	out := Record{ID: run.ID, Source: run.Source, Origin: run.Origin, Profile: run.Profile, Title: run.Title, State: run.State,
		Deliver: run.Deliver, Session: cmp.Or(run.Reply.Session, session), Started: run.Started, Ended: run.Ended, Reply: run.Reply,
		PID: os.Getpid(), Owner: r.services.id, Attempt: max(run.Attempt, 1)}
	if !run.Ended.IsZero() {
		out.PID = 0
	}
	for _, sending := range run.Sent {
		out.Sent = append(out.Sent, *sending)
	}
	return out
}

// Keeps the run as it stands in the profile's folder: among those going on while it does, among those that ended once it did. One save of
// the run goes at a time, the state read and written together, so a delivery tried again never lands an older state over a newer one
func (r *Runner) save(run *Run) {
	run.saving.Lock()
	defer run.saving.Unlock()
	record := r.Record(run)
	data, err := json.Marshal(record)
	if record.Ended.IsZero() {
		// The live record keeps what was asked, so an icebath that finds it cut off takes it up
		data, err = liveRecord(record, run)
	}
	if err != nil {
		return
	}
	// A run of a profile deleted meanwhile, such as one that ended as the delete stopped it, is not kept: the write would make the
	// profile's folder again
	if !r.config.Exists(record.Profile) {
		log.Debug().Str("run", record.ID).Str("profile", record.Profile).Msg("A run of a profile that is gone was not kept")
		return
	}
	path := r.endedPath(record.Profile, record.ID)
	switch {
	case record.Ended.IsZero():
		path = r.livePath(record.Profile, record.ID, recordExt)
	case run.kept && !fsx.IsFile(path):
		// The run went with the oldest the profile lets go of since it was kept, so a delivery tried again keeps it no more
		return
	}
	defer r.readings.forget(path)
	if err := fsx.Write(path, data, 0o600); err != nil {
		log.Warn().Str("run", record.ID).Str("profile", record.Profile).Err(err).Msg("A run could not be kept in its profile's folder")
		return
	}
	if !record.Ended.IsZero() {
		run.kept = true
		// The file's time stays when the run ended, which the runs a profile keeps are let go of by, however often a delivery updates it
		os.Chtimes(path, time.Time{}, record.Ended)
	}
}

// Lets go of what told every icebath the run goes on, once it ended and was kept with those that did
func (r *Runner) ended(run *Run) {
	os.Remove(r.livePath(run.Profile, run.ID, recordExt))
	os.Remove(r.livePath(run.Profile, run.ID, stopExt))
	if run.held != nil {
		os.Remove(r.livePath(run.Profile, run.ID, lockExt))
		run.held()
		run.held = nil
	}
}

// Lets the runs of the profile that ended go past the number it keeps, the oldest first
func (r *Runner) trim(cfg *config.Config) {
	kept := cfg.GetInt(runnerconfig.Kept)
	for i, file := range r.endedFiles(cfg.Profile()) {
		if i >= kept {
			os.Remove(file.path)
		}
	}
}

// Files of the runs of the profile that ended, newest first
func (r *Runner) endedFiles(profile string) []recordFile {
	at, folder := time.Now(), r.folder(profile)
	matches, _ := filepath.Glob(filepath.Join(folder, "*"+recordExt))
	files := make([]recordFile, 0, len(matches))
	for _, path := range matches {
		if seen, ok := factsOf(path); ok {
			files = append(files, recordFile{folder: folder, path: path, facts: seen, at: at})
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

// Runs of the profile that ended, in this icebath or another, newest first, as many as the profile keeps
func (r *Runner) Recent(profile string) []Record {
	cfg := r.Settings(cmp.Or(profile, r.config.Profile()))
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
	// What was read of the files past those the list takes now is let go, so no more runs are kept as read than the list shows
	r.readings.prune(r.folder(cfg.Profile()), files[:read])
	slices.SortStableFunc(out, func(a, b Record) int { return b.Ended.Compare(a.Ended) })
	// How their results stand now, as the queue keeps them
	r.overlay(cfg.Profile(), out)
	return out
}

// How long after a change of a file its times may still not tell it from a change right after it, as a file system may keep them to the
// second or two
const settle = 2 * time.Second

// What tells whether a file of runs was written since it was read: the file itself, its size, the time its bytes changed and, where the
// system keeps one, the time the file changed, which a write that puts the time of its bytes back still moves
type facts struct {
	id                identity
	size              int64
	modified, changed time.Time
}

// Whether the facts are those of the same file unchanged
func (f facts) same(other facts) bool {
	return f.id.same(other.id) && f.size == other.size && f.modified.Equal(other.modified) && f.changed.Equal(other.changed)
}

// A file of runs as a listing of its folder found it: the folder, its path, its facts, and when they were taken
type recordFile struct {
	folder, path string
	facts        facts
	at           time.Time
}

// A run as a file held it when read, and the file as it was then; false for a file that does not read as a run
type reading struct {
	file   recordFile
	record Record
	ok     bool
}

// Whether the reading still stands for the file as now listed: the same file unchanged, read long enough after its last change that no
// later one could keep its times
func (k reading) holds(now recordFile) bool {
	return k.file.facts.same(now.facts) && k.file.at.Sub(latest(k.file.facts.modified, k.file.facts.changed)) >= settle
}

// The later of two times
func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// Most folders of runs whose files are kept as read at once, past which the one listed longest ago is let go
const keptFolders = 64

// What was read of the files of runs, by folder then by path, each folder holding only the files its last listing found
type readings struct {
	mu      sync.Mutex
	folders map[string]*shelf
}

// The files of one folder of runs as read, and when the folder was last listed
type shelf struct {
	files map[string]reading
	used  time.Time
}

// Shelf of the folder, made when missing, the one listed longest ago let go past the most kept. Called holding the lock of the readings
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

// The run the file keeps as readRecord reads it, a copy of its own, read again only once the file changed since it was last read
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

// Lets go of what was read of the files of the folder but those given, the ones its listing found and the call read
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

// Lets go of what was read of the file at the path, as it is written
func (k *readings) forget(path string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if held := k.folders[filepath.Dir(path)]; held != nil {
		delete(held.files, path)
	}
}

// The run a file of the profile's folder keeps; false for one that does not read, or whose id is not the name of its file, so no record
// names files outside the folder of runs to stop or remove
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

// Runs of the profile going on in other icebaths of this computer, oldest first. A run whose icebath ended without seeing it to its end is
// told as left, even when a later icebath came to have the pid it had: the keeper takes it up as its feature asks, and until then it is
// one of the profile's runs still, so nothing takes it for gone
func (r *Runner) elsewhere(profile string) []Record {
	at := time.Now()
	folder := filepath.Join(r.folder(profile), "live")
	matches, _ := filepath.Glob(filepath.Join(folder, "*"+recordExt))
	var out []Record
	var listed []recordFile
	for _, path := range matches {
		// A file keeps the run its name is the id of, so a run of this icebath is known by the name alone and its file never read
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
		file := recordFile{folder: folder, path: path, facts: seen, at: at}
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
			// A run of this icebath that ended a moment ago holds its lock until it let go of its files
			if record.PID != os.Getpid() {
				out = append(out, record)
			}
			continue
		}
		// Its icebath let go of the lock: the run ended there, whose files go, or that icebath ended first, or stopped and left it cut off,
		// which the keeper of the icebath running the profile's schedules takes up as its feature asks
		if fsx.Exists(path) && !fsx.IsFile(r.endedPath(profile, record.ID)) {
			release()
			r.nudge()
			record.State = Left
			out = append(out, record)
			continue
		}
		os.Remove(path)
		os.Remove(r.livePath(profile, record.ID, stopExt))
		os.Remove(lock)
		release()
	}
	r.readings.prune(folder, listed)
	slices.SortFunc(out, func(a, b Record) int { return a.Started.Compare(b.Started) })
	return out
}

// Asks the icebath that runs the run of the profile to stop it, saying why, which it does within a few seconds
func (r *Runner) ask(profile, id, why string) error {
	return fsx.Write(r.livePath(profile, id, stopExt), []byte(why), 0o600)
}

// Most of a stop's reason that is read, a sentence being far less
const maxWhy = 4 << 10

// Why another icebath asked the run of the profile to stop, false when nothing asked
func (r *Runner) asked(profile, id string) (string, bool) {
	f, err := os.Open(r.livePath(profile, id, stopExt))
	if err != nil {
		return "", false
	}
	defer f.Close()
	data, _ := io.ReadAll(io.LimitReader(f, maxWhy))
	return cmp.Or(strings.TrimSpace(strings.ToValidUTF8(string(data), "")), "The run was stopped."), true
}

// Whether the profile has runs going on in another icebath of this computer
func (r *Runner) runsElsewhere(profile string) bool {
	return len(r.elsewhere(profile)) > 0
}
