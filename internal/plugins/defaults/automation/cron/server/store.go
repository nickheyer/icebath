package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Store manages persisted cron jobs, run outputs, and notepads under a profile's cron directory using file locks.
type Store struct {
	dir string
}

type file struct {
	Jobs      []*Job    `json:"jobs"`
	UpdatedAt time.Time `json:"updated_at"`
}

// lockWait is the maximum time to wait for the cron store file lock.
const lockWait = 10 * time.Second

func storeOf(cfg *config.Config) *Store {
	return &Store{dir: filepath.Join(cfg.ProfileDir(cfg.Profile()), "cron")}
}

func (s *Store) path() string { return filepath.Join(s.dir, "jobs.json") }

// lock acquires the exclusive file lock for the cron store.
func (s *Store) lock(ctx context.Context) (func(), error) {
	return fsx.Lock(ctx, filepath.Join(s.dir, ".jobs.lock"), lockWait)
}

// Load returns copies of all jobs in jobs.json, using an in-memory cache when the file version is unchanged and settled.
func (s *Store) Load() ([]*Job, error) {
	path := s.path()
	version, settled := fsx.Settled(path)
	if jobs, ok := jobFiles.held(path, version, settled); ok {
		return jobs, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		jobFiles.forget(path)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	jobs, err := s.decode(data)
	if err != nil {
		return nil, err
	}
	if settled && version != "" {
		jobFiles.keep(path, readJobs{version: version, jobs: cloned(jobs)})
	} else {
		jobFiles.forget(path)
	}
	return jobs, nil
}

// fresh reads and decodes jobs.json directly from disk.
func (s *Store) fresh() ([]*Job, error) {
	data, err := os.ReadFile(s.path())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.decode(data)
}

// decode unmarshals jobs.json bytes and initializes default job state and schedule hashes.
func (s *Store) decode(data []byte) ([]*Job, error) {
	var f file
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("Failed to parse jobs file %s: %w. Fix or remove it to resume scheduling.", s.path(), err)
	}
	// A person may edit the file, so a job set to null is left out, and no reader meets a nil job.
	f.Jobs = slices.DeleteFunc(f.Jobs, func(job *Job) bool { return job == nil })
	for _, job := range f.Jobs {
		if job.State == "" {
			job.State = Scheduled
		}
		// Populate schedule hash from the job ID for H offset evaluation.
		job.Schedule.Hash = job.ID
	}
	return f.Jobs, nil
}

func (s *Store) save(jobs []*Job) error {
	f := file{Jobs: jobs, UpdatedAt: time.Now()}
	if f.Jobs == nil {
		f.Jobs = []*Job{}
	}
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	defer jobFiles.forget(s.path())
	uid, gid, known := owner(s.path(), s.dir)
	if err := fsx.Replace(s.path(), append(data, '\n'), 0o600); err != nil {
		return err
	}
	keepOwner(s.path(), uid, gid, known)
	return nil
}

// keptFiles caps the number of cached jobs.json entries before clearing the cache.
const keptFiles = 64

// readJobs pairs a settled file version token with the decoded jobs slice.
type readJobs struct {
	version string
	jobs    []*Job
}

// shelf caches decoded jobs.json slices keyed by file path.
type shelf struct {
	mu   sync.Mutex
	kept map[string]readJobs
}

// jobFiles is the process-wide cache of settled jobs.json files.
var jobFiles shelf

// held returns cloned cached jobs if path is settled and matches version.
func (f *shelf) held(path, version string, settled bool) ([]*Job, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	kept, ok := f.kept[path]
	if !ok || !settled || version == "" || kept.version != version {
		return nil, false
	}
	return cloned(kept.jobs), true
}

// keep stores a decoded jobs snapshot in the cache.
func (f *shelf) keep(path string, read readJobs) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.kept == nil || len(f.kept) >= keptFiles {
		f.kept = map[string]readJobs{}
	}
	f.kept[path] = read
}

// forget evicts path from the cache.
func (f *shelf) forget(path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.kept, path)
}

// cloned returns a deep copy of jobs.
func cloned(jobs []*Job) []*Job {
	if jobs == nil {
		return nil
	}
	out := make([]*Job, len(jobs))
	for i, job := range jobs {
		if job != nil {
			out[i] = job.clone()
		}
	}
	return out
}

// Change locks, loads, mutates, and persists jobs.json when the job list changes.
func (s *Store) Change(ctx context.Context, change func(jobs []*Job) ([]*Job, error)) error {
	_, err := s.commit(ctx, change)
	return err
}

// commit is Change that also reports whether a save landed.
func (s *Store) commit(ctx context.Context, change func(jobs []*Job) ([]*Job, error)) (bool, error) {
	release, err := s.lock(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	jobs, err := s.fresh()
	if err != nil {
		return false, err
	}
	before, err := json.Marshal(jobs)
	if err != nil {
		return false, err
	}
	if jobs, err = change(jobs); err != nil {
		return false, err
	}
	after, err := json.Marshal(jobs)
	if err != nil {
		return false, err
	}
	// Skip writing when nothing changed or when an empty job list has no file on disk yet.
	if bytes.Equal(before, after) || len(jobs) == 0 && !fsx.Exists(s.path()) {
		return false, nil
	}
	return true, s.save(jobs)
}

// rewrite saves jobs.json unchanged under the store lock, confirming that a real save lands.
func (s *Store) rewrite(ctx context.Context) error {
	release, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	jobs, err := s.fresh()
	if err != nil {
		return err
	}
	return s.save(jobs)
}

// Update applies change to a single job matching id under the store lock.
func (s *Store) Update(ctx context.Context, id string, change func(job *Job) error) (*Job, error) {
	var out *Job
	err := s.Change(ctx, func(jobs []*Job) ([]*Job, error) {
		for _, job := range jobs {
			if job.ID == id {
				out = job
				return jobs, change(job)
			}
		}
		return nil, errGone(id)
	})
	return out, err
}

// missingJob reports that no job matches a reference.
type missingJob struct{ ref string }

func (m missingJob) Error() string {
	return fmt.Sprintf("Job %q not found. Run /cron list to see existing jobs.", m.ref)
}

func errGone(ref string) error {
	return missingJob{ref: ref}
}

// Find resolves a job by exact ID, unique case-insensitive name, or ID prefix (at least 4 characters).
func Find(jobs []*Job, ref string) (*Job, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, errors.New("Job ID or name is required.")
	}
	for _, job := range jobs {
		if job.ID == ref {
			return job, nil
		}
	}
	var hits []*Job
	for _, job := range jobs {
		if strings.EqualFold(job.Name, ref) || (len(ref) >= 4 && strings.HasPrefix(job.ID, ref)) {
			hits = append(hits, job)
		}
	}
	switch len(hits) {
	case 0:
		return nil, errGone(ref)
	case 1:
		return hits[0], nil
	}
	ids := make([]string, len(hits))
	for i, job := range hits {
		ids[i] = job.ID
	}
	return nil, fmt.Errorf("%q matches %d jobs: %s. Specify an exact ID.", ref, len(hits), strs.And(ids))
}

// outputs returns the directory containing saved run outputs for job id.
func (s *Store) outputs(id string) string { return filepath.Join(s.dir, "output", id) }

// outputLayout formats timestamps for saved run output filenames.
const outputLayout = "2006-01-02_15-04-05"

// keep writes a run output file and prunes older outputs beyond the retention count.
func (s *Store) keep(job *Job, at time.Time, text string, kept int) (string, error) {
	path := filepath.Join(s.outputs(job.ID), at.UTC().Format(outputLayout)+".md")
	if err := fsx.Write(path, []byte(text), 0o600); err != nil {
		return "", err
	}
	runs, _ := s.Runs(job.ID)
	for _, old := range runs[min(len(runs), max(kept, 1)):] {
		os.Remove(old.Path)
	}
	return path, nil
}

// Output describes a saved run output file.
type Output struct {
	Path string
	At   time.Time
	Size int64
}

// Runs lists saved output files for job id, ordered newest first.
func (s *Store) Runs(id string) ([]Output, error) {
	entries, err := os.ReadDir(s.outputs(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Output
	for _, entry := range entries {
		at, err := time.Parse(outputLayout, strings.TrimSuffix(entry.Name(), ".md"))
		if err != nil || entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		out = append(out, Output{Path: filepath.Join(s.outputs(id), entry.Name()), At: at, Size: info.Size()})
	}
	slices.SortFunc(out, func(a, b Output) int { return b.At.Compare(a.At) })
	return out, nil
}

// forget deletes saved outputs, notepad, monitor snapshot, and run lock for job id.
func (s *Store) forget(id string) {
	os.RemoveAll(s.outputs(id))
	os.Remove(s.notepad(id))
	os.Remove(s.snapshot(id))
	os.Remove(s.running(id))
}

// notepad returns the path to the persistent key-value notepad JSON file for job id.
func (s *Store) notepad(id string) string { return filepath.Join(s.dir, "notepad", id+".json") }

const (
	maxNoteKey   = 128
	maxNoteValue = 16 << 10
	maxNotepad   = 64 << 10
)

// Note is one notepad entry: its value and when it was last set.
type Note struct {
	Value   string    `json:"value"`
	Updated time.Time `json:"updated_at,omitzero"`
}

// readNotes loads the notepad entries for job id from disk.
func (s *Store) readNotes(id string) (map[string]Note, error) {
	data, err := os.ReadFile(s.notepad(id))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]Note{}, nil
	}
	if err != nil {
		return nil, err
	}
	notes := map[string]Note{}
	if err := json.Unmarshal(data, &notes); err != nil {
		return nil, fmt.Errorf("Failed to parse notepad %s: %w.", s.notepad(id), err)
	}
	return notes, nil
}

// Entries reads the job's notepad entries under the store lock.
func (s *Store) Entries(ctx context.Context, id string) (map[string]Note, error) {
	release, err := s.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return s.readNotes(id)
}

// Notes reads the job's notepad values under the store lock.
func (s *Store) Notes(ctx context.Context, id string) (map[string]string, error) {
	entries, err := s.Entries(ctx, id)
	if err != nil {
		return nil, err
	}
	notes := make(map[string]string, len(entries))
	for key, entry := range entries {
		notes[key] = entry.Value
	}
	return notes, nil
}

// noteKey trims a notepad key and checks it and value against the notepad limits.
func noteKey(key, value string) (string, error) {
	key = strings.TrimSpace(key)
	switch {
	case key == "":
		return "", errors.New("Note key is required.")
	case utf8.RuneCountInString(key) > maxNoteKey:
		return "", fmt.Errorf("Note key must be at most %d characters.", maxNoteKey)
	case len(value) > maxNoteValue:
		return "", fmt.Errorf("Note value must be at most %s.", strs.Size(maxNoteValue))
	}
	return key, nil
}

// writeNotes saves the notepad of job id, refusing one past maxNotepad. The caller holds the store lock.
func (s *Store) writeNotes(id string, notes map[string]Note) error {
	total := 0
	for k, v := range notes {
		total += len(k) + len(v.Value)
	}
	if total > maxNotepad {
		return fmt.Errorf("Job notepad would exceed %s. Remove unused notes first.", strs.Size(maxNotepad))
	}
	data, err := json.MarshalIndent(notes, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Replace(s.notepad(id), data, 0o600)
}

// Note sets or deletes a notepad entry for job id under the store lock.
func (s *Store) Note(ctx context.Context, id, key, value string) error {
	key, err := noteKey(key, value)
	if err != nil {
		return err
	}
	release, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	notes, err := s.readNotes(id)
	if err != nil {
		return err
	}
	if value == "" {
		delete(notes, key)
	} else {
		notes[key] = Note{Value: value, Updated: time.Now()}
	}
	return s.writeNotes(id, notes)
}

// Rename moves the notepad entry from of job id to key in one write under the store lock, with value as its value, or the value it has
// when value is empty. It refuses a missing from and a key another entry holds, and a rename that would take the notepad past its limit
// leaves the notepad as it was.
func (s *Store) Rename(ctx context.Context, id, from, key, value string) error {
	from = strings.TrimSpace(from)
	key, err := noteKey(key, value)
	if err != nil {
		return err
	}
	release, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	notes, err := s.readNotes(id)
	if err != nil {
		return err
	}
	old, found := notes[from]
	_, taken := notes[key]
	switch {
	case !found:
		return fmt.Errorf("The notepad has no key %s to rename.", from)
	case key != from && taken:
		return fmt.Errorf("The notepad already has a key %s. Delete it first, or choose another key.", key)
	}
	delete(notes, from)
	notes[key] = Note{Value: cmp.Or(value, old.Value), Updated: time.Now()}
	return s.writeNotes(id, notes)
}

// notesSection formats the job's notepad entries as a markdown prompt section.
func (s *Store) notesSection(ctx context.Context, id string) string {
	notes, err := s.Notes(ctx, id)
	if err != nil || len(notes) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Job notepad\nThese notes persist across runs. Update entries with the cronjob tool (action \"note\") " +
		"by providing key and value. An empty value removes the note.\n\n")
	for _, key := range slices.Sorted(maps.Keys(notes)) {
		fmt.Fprintf(&b, "- %s: %s\n", key, notes[key])
	}
	return b.String() + "\n"
}

func (s *Store) snapshot(id string) string { return s.outputs(id) + ".monitor" }
