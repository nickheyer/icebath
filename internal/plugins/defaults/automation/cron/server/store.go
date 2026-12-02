package server

import (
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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Jobs of one profile, kept in cron/jobs.json of its folder, which a distribution of the profile ships; each change is made under a lock
// of the file so the scheduler of one icebath and the screens of another don't lose each other's changes
type Store struct {
	dir string
}

type file struct {
	Jobs      []*Job    `json:"jobs"`
	UpdatedAt time.Time `json:"updated_at"`
}

// How long a change waits for another icebath to let go of the lock of the jobs
const lockWait = 10 * time.Second

func storeOf(cfg *config.Config) *Store {
	return &Store{dir: filepath.Join(cfg.ProfileDir(cfg.Profile()), "cron")}
}

func (s *Store) path() string { return filepath.Join(s.dir, "jobs.json") }

// Takes the lock of the jobs and what is kept beside them, waiting for another icebath that holds it
func (s *Store) lock(ctx context.Context) (func(), error) {
	return fsx.Lock(ctx, filepath.Join(s.dir, ".jobs.lock"), lockWait)
}

// Jobs as the file holds them, none when there is no file, each job the caller's own; the file read again only once it changed
func (s *Store) Load() ([]*Job, error) {
	path := s.path()
	read := time.Now()
	info, err := os.Stat(path)
	if err == nil {
		if jobs, ok := jobFiles.held(path, info); ok {
			return jobs, nil
		}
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
	if info != nil {
		jobFiles.keep(path, readJobs{file: info, read: read, jobs: cloned(jobs)})
	}
	return jobs, nil
}

// Jobs as the file holds them now, read from the file itself, none when there is no file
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

// Jobs as the bytes of the file hold them, a job with no state scheduled
func (s *Store) decode(data []byte) ([]*Job, error) {
	var f file
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("The jobs file %s can't be read: %w. Fix or move it to schedule jobs again.", s.path(), err)
	}
	for _, job := range f.Jobs {
		if job.State == "" {
			job.State = Scheduled
		}
		// H of the job's cron expression takes its value from the job's id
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
	return fsx.Replace(s.path(), append(data, '\n'), 0o600)
}

// How long after a change of a file its size and time of change may still not tell it from a change right after it, as a file system may
// keep the time of change to the second or two
const settle = 2 * time.Second

// Most files of jobs kept as read at once, past which they are all let go
const keptFiles = 64

// A jobs.json as read: the file then, when it was read, and the jobs it held
type readJobs struct {
	file os.FileInfo
	read time.Time
	jobs []*Job
}

// The files of jobs as read, by path, each kept while it stays as it was
type shelf struct {
	mu   sync.Mutex
	kept map[string]readJobs
}

// The files of jobs of every profile as this icebath read them
var jobFiles shelf

// The jobs the file at the path held as last read, each a copy of its own, while the facts are those of the file read and unchanged since:
// the same file of the same size and time of change, read long enough after that change that no later one could keep its time
func (f *shelf) held(path string, info os.FileInfo) ([]*Job, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	kept, ok := f.kept[path]
	if !ok || !os.SameFile(kept.file, info) || info.Size() != kept.file.Size() || !info.ModTime().Equal(kept.file.ModTime()) ||
		kept.read.Sub(kept.file.ModTime()) < settle {
		return nil, false
	}
	return cloned(kept.jobs), true
}

// Keeps the jobs the file at the path held as read
func (f *shelf) keep(path string, read readJobs) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.kept == nil || len(f.kept) >= keptFiles {
		f.kept = map[string]readJobs{}
	}
	f.kept[path] = read
}

// Lets go of what was read of the file at the path, as it is written or found gone
func (f *shelf) forget(path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.kept, path)
}

// Copy of the jobs, each a copy of its own, nil where one is nil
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

// Changes the jobs under the lock of the file, read from the file itself, saved when change returns no error
func (s *Store) Change(ctx context.Context, change func(jobs []*Job) ([]*Job, error)) error {
	release, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	jobs, err := s.fresh()
	if err != nil {
		return err
	}
	if jobs, err = change(jobs); err != nil {
		return err
	}
	return s.save(jobs)
}

// Changes the job of the id under the lock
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

func errGone(ref string) error {
	return fmt.Errorf("There is no job %s. Open the list of jobs to see those there are.", ref)
}

// The job an id, the start of an id or a name names
func Find(jobs []*Job, ref string) (*Job, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, errors.New("Name a job by its id or its name.")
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
	return nil, fmt.Errorf("%s names %d jobs: %s. Name one by its id.", ref, len(hits), strs.And(ids))
}

// Folder of the outputs of a job's runs
func (s *Store) outputs(id string) string { return filepath.Join(s.dir, "output", id) }

// Name of the file of a run's output by its time
const outputLayout = "2006-01-02_15-04-05"

// Keeps the output of a run, the oldest let go past the number kept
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

// One kept output of a run
type Output struct {
	Path string
	At   time.Time
	Size int64
}

// Kept outputs of the job, newest first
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

// Text of the last run of the job, empty when it has none
func (s *Store) Last(id string) string {
	runs, _ := s.Runs(id)
	if len(runs) == 0 {
		return ""
	}
	data, _ := os.ReadFile(runs[0].Path)
	return string(data)
}

// Removes what is kept of a job beside it: its outputs, notepad, what its monitor saw and the lock of its runs
func (s *Store) forget(id string) {
	os.RemoveAll(s.outputs(id))
	os.Remove(s.notepad(id))
	os.Remove(s.snapshot(id))
	os.Remove(s.running(id))
}

// Notes a job keeps across its runs, which it reads in its prompt and writes with the cronjob tool
func (s *Store) notepad(id string) string { return filepath.Join(s.dir, "notepad", id+".json") }

const (
	maxNoteKey   = 128
	maxNoteValue = 16 << 10
	maxNotepad   = 64 << 10
)

// Notes of the job as the file holds them
func (s *Store) readNotes(id string) (map[string]string, error) {
	data, err := os.ReadFile(s.notepad(id))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	notes := map[string]string{}
	if err := json.Unmarshal(data, &notes); err != nil {
		return nil, fmt.Errorf("The notepad %s can't be read: %w.", s.notepad(id), err)
	}
	return notes, nil
}

// Notes of the job, read under the lock of the jobs so a change another icebath makes is never half read
func (s *Store) Notes(ctx context.Context, id string) (map[string]string, error) {
	release, err := s.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return s.readNotes(id)
}

// Sets a note under the lock of the jobs, removed when the value is empty
func (s *Store) Note(ctx context.Context, id, key, value string) error {
	key = strings.TrimSpace(key)
	switch {
	case key == "":
		return errors.New("A note needs a key.")
	case utf8.RuneCountInString(key) > maxNoteKey:
		return fmt.Errorf("A note's key may be at most %d characters.", maxNoteKey)
	case len(value) > maxNoteValue:
		return fmt.Errorf("A note may be at most %s.", strs.Size(maxNoteValue))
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
		notes[key] = value
	}
	total := 0
	for k, v := range notes {
		total += len(k) + len(v)
	}
	if total > maxNotepad {
		return fmt.Errorf("The job's notepad would pass %s. Remove notes it no longer needs first.", strs.Size(maxNotepad))
	}
	data, err := json.MarshalIndent(notes, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Replace(s.notepad(id), data, 0o600)
}

// Section of the prompt with the job's notes, empty for none
func (s *Store) notesSection(ctx context.Context, id string) string {
	notes, err := s.Notes(ctx, id)
	if err != nil || len(notes) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Notepad of the job\nThese notes stay from one run of the job to the next. Change one with the cronjob tool, action " +
		"note, giving its key and value. An empty value removes the note.\n\n")
	for _, key := range slices.Sorted(maps.Keys(notes)) {
		fmt.Fprintf(&b, "- %s: %s\n", key, notes[key])
	}
	return b.String() + "\n"
}

func (s *Store) snapshot(id string) string { return s.outputs(id) + ".monitor" }
