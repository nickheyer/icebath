// The files the agent made that disk cleanup tracks for each profile, and their safe deletion: the record of what is tracked, the rules of
// what may be tracked and when it goes, and the runs that delete what is due
package cleanup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/logx"
)

// Folder of a profile the record and the audit log are kept in, the record, the copy of it kept before each change, the lock its changes
// take, and the audit log
const (
	Folder  = "disk-cleanup"
	File    = "tracked.json"
	copied  = "tracked.json.bak"
	lock    = "tracked.json.lock"
	LogFile = "cleanup.log"
)

// Longest a change of the record waits for another process changing it
const held = 30 * time.Second

// Kinds of what is tracked, as alpha names them
const (
	Temp       = "temp"
	Test       = "test"
	Research   = "research"
	Download   = "download"
	Browser    = "chrome-profile"
	CronOutput = "cron-output"
	Other      = "other"
)

// Every kind a tracked path may be of
var Categories = []string{Temp, Test, Research, Download, Browser, CronOutput, Other}

// One path the cleanup tracks
type Entry struct {
	// Links followed, as it was tracked
	Path     string    `json:"path"`
	At       time.Time `json:"timestamp"`
	Category string    `json:"category"`
	// Bytes it held as icebath last left it, every file below it for a folder
	Size int64 `json:"size"`
	Dir  bool  `json:"dir,omitempty"`
	// When it last changed as icebath last left it, the newest change below it for a folder: a person changing it moves this, and the
	// cleanup leaves it alone from then on
	Modified time.Time `json:"modified"`
	// Folder it was tracked under, which its deletion never leaves
	Root string `json:"root"`
	// Tool that made it, or manual for one a user tracked
	By      string `json:"by,omitempty"`
	Session string `json:"session,omitempty"`
}

// What one run of the cleanup did
type Run struct {
	At time.Time `json:"at"`
	// What started it: session_end, schedule or person
	Why     string `json:"why"`
	Deleted int    `json:"deleted"`
	Folders int    `json:"folders"`
	Freed   int64  `json:"freed"`
	// What it left in place and stopped tracking, and why, sentences
	Kept []string `json:"kept,omitempty"`
	// Deletions that failed, sentences
	Errors []string `json:"errors,omitempty"`
}

// The record of a profile: what is tracked, what the cleanup freed since the record began, its last run and when the schedule last ran
type Record struct {
	Entries   []Entry   `json:"entries"`
	Freed     int64     `json:"freed"`
	Deleted   int       `json:"deleted"`
	Last      *Run      `json:"last,omitempty"`
	Scheduled time.Time `json:"scheduled,omitzero"`
}

// Disk cleanup of every profile
type Cleanup struct {
	config *config.Config
	// What every feature keeps for a profile, as the Backup contract has it, which the cleanup never tracks
	kept *backup.Backup
	mu   sync.Mutex
	// Profiles whose run goes on now
	running map[string]bool
	// Audit log of each profile, open while icebath runs
	logs map[string]*logx.File
	// Profiles whose record did not read and came back from its copy or started again, and when, since the process started
	mended map[string]Mend
}

// What happened to a record that did not read
type Mend struct {
	At time.Time
	// It came back from its copy, otherwise it started again
	Copy bool
}

func New(cfg *config.Config, kept *backup.Backup) *Cleanup {
	return &Cleanup{config: cfg, kept: kept, running: map[string]bool{}, logs: map[string]*logx.File{}, mended: map[string]Mend{}}
}

// Folder of the record of the profile of the settings
func Dir(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), Folder)
}

// File of the record of the profile of the settings
func Path(cfg *config.Config) string {
	return filepath.Join(Dir(cfg), File)
}

// Audit log of the profile of the settings
func LogPath(cfg *config.Config) string {
	return filepath.Join(Dir(cfg), LogFile)
}

// Appends a stamped line to the audit log of the profile, masked as every log line is. A log that can't be written loses the line
func (c *Cleanup) Log(cfg *config.Config, message string) {
	path := LogPath(cfg)
	c.mu.Lock()
	file := c.logs[path]
	if file == nil {
		file = logs.File(cfg, path)
		c.logs[path] = file
	}
	c.mu.Unlock()
	file.Write([]byte("[" + time.Now().UTC().Format(time.DateTime) + "] " + redact.Logged(message) + "\n"))
}

// Closes the audit logs, as icebath exits
func (c *Cleanup) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var errs []error
	for path, file := range c.logs {
		errs = append(errs, file.Close())
		delete(c.logs, path)
	}
	return errors.Join(errs...)
}

// The record as a file holds it, false when the file does not parse
func parse(data []byte) (Record, bool) {
	// A byte order mark a program that saved the file in UTF-8 put first
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	var record Record
	if err := json.Unmarshal(data, &record); err != nil {
		return Record{}, false
	}
	return record, true
}

// The record of the profile: none for a profile that tracked nothing yet. Read back from its copy when the file does not parse, otherwise
// begun again, either said in the audit log and kept for the doctor
func (c *Cleanup) Load(cfg *config.Config) (Record, error) {
	path := Path(cfg)
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Record{}, nil
	case err != nil:
		return Record{}, err
	}
	if record, ok := parse(data); ok {
		return record, nil
	}
	if kept, err := os.ReadFile(filepath.Join(Dir(cfg), copied)); err == nil {
		if record, ok := parse(kept); ok {
			c.Log(cfg, "WARN: tracked.json corrupted — restored from .bak")
			c.mend(cfg, true)
			return record, nil
		}
	}
	c.Log(cfg, "WARN: tracked.json corrupted, no backup — starting fresh")
	c.mend(cfg, false)
	return Record{}, nil
}

func (c *Cleanup) mend(cfg *config.Config, copy bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mended[cfg.Profile()] = Mend{At: time.Now(), Copy: copy}
}

// How the record of the profile last failed to read since the process started, false when it never did
func (c *Cleanup) Mended(profile string) (Mend, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.mended[profile]
	return m, ok
}

// Keeps the record of the profile, the one before it copied beside it first
func save(cfg *config.Config, record Record) error {
	if record.Entries == nil {
		record.Entries = []Entry{}
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	path := Path(cfg)
	if fsx.IsFile(path) {
		if err := fsx.Copy(path, filepath.Join(Dir(cfg), copied)); err != nil {
			return err
		}
	}
	return fsx.Write(path, data, 0o600)
}

// Changes the record of the profile under its lock, whichever process changes it, and keeps it once change returned no error
func (c *Cleanup) change(ctx context.Context, cfg *config.Config, change func(record *Record) error) error {
	release, err := fsx.Lock(ctx, filepath.Join(Dir(cfg), lock), held)
	if err != nil {
		return err
	}
	defer release()
	record, err := c.Load(cfg)
	if err != nil {
		return err
	}
	if err := change(&record); err != nil {
		return err
	}
	return save(cfg, record)
}

// Whether the folder of the record of the profile takes writes, why not as an error
func Writable(cfg *config.Config) error {
	dir := Dir(cfg)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	probe, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return err
	}
	name := probe.Name()
	probe.Close()
	return os.Remove(name)
}

// What a path holds as icebath leaves it: its bytes, every file below it for a folder, and its newest change
func measure(path string) (size int64, modified time.Time, dir bool, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, time.Time{}, false, err
	}
	if !info.IsDir() {
		return info.Size(), info.ModTime(), false, nil
	}
	modified = info.ModTime()
	err = filepath.WalkDir(path, func(at string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		found, err := entry.Info()
		if err != nil {
			return nil
		}
		if found.ModTime().After(modified) {
			modified = found.ModTime()
		}
		if found.Mode().IsRegular() {
			size += found.Size()
		}
		return nil
	})
	return size, modified, true, err
}

// Tracks the path for the profile under the category, guessed from where it lies and its name when empty: refused, with the reason in the
// audit log, for one that is not there, lies outside every folder the cleanup may track in, or that it must never track. A path tracked
// already is noted as icebath leaves it now. The entry, and whether it was tracked again
func (c *Cleanup) Track(ctx context.Context, cfg *config.Config, path, category, by, session, cwd string) (Entry, bool, error) {
	if category != "" && !slices.Contains(Categories, category) {
		c.Log(cfg, fmt.Sprintf("WARN: unknown category %q, using \"other\"", category))
		category = Other
	}
	resolved := fsx.Resolved(fsx.ExpandHome(path))
	if !fsx.Lexists(resolved) {
		c.Log(cfg, fmt.Sprintf("SKIP: %s (does not exist)", resolved))
		return Entry{}, false, nil
	}
	root, ok := c.rootOf(cfg, resolved, cwd)
	if !ok {
		c.Log(cfg, fmt.Sprintf("REJECT: %s (outside the folders disk cleanup may track in)", resolved))
		return Entry{}, false, nil
	}
	if guessed := c.guess(ctx, cfg, resolved, root); category == "" {
		if category = guessed; category == "" {
			return Entry{}, false, nil
		}
	} else if why := c.never(ctx, cfg, resolved, root); why != "" {
		c.Log(cfg, fmt.Sprintf("REJECT: %s (%s)", resolved, why))
		return Entry{}, false, nil
	}
	size, modified, dir, err := measure(resolved)
	if err != nil {
		return Entry{}, false, err
	}
	entry := Entry{Path: resolved, At: time.Now().UTC(), Category: category, Size: size, Dir: dir, Modified: modified, Root: root, By: by,
		Session: session}
	fresh := true
	err = c.change(ctx, cfg, func(record *Record) error {
		if at := slices.IndexFunc(record.Entries, func(e Entry) bool { return e.Path == resolved }); at >= 0 {
			fresh = false
			record.Entries[at].Size, record.Entries[at].Modified, record.Entries[at].Dir = size, modified, dir
			entry = record.Entries[at]
			return nil
		}
		record.Entries = append(record.Entries, entry)
		return nil
	})
	if err != nil {
		return Entry{}, false, err
	}
	if fresh {
		c.Log(cfg, fmt.Sprintf("TRACKED: %s (%s, %s)", resolved, category, Size(size)))
	}
	return entry, fresh, nil
}

// Notes a tracked path as icebath leaves it now, after a tool of the agent wrote it again, so a later deletion knows the change was the
// agent's. Whether the path was tracked
func (c *Cleanup) Refresh(ctx context.Context, cfg *config.Config, path string) (bool, error) {
	resolved := fsx.Resolved(fsx.ExpandHome(path))
	record, err := c.Load(cfg)
	if err != nil || !slices.ContainsFunc(record.Entries, func(e Entry) bool { return e.Path == resolved || fsx.Within(resolved, e.Path) }) {
		return false, err
	}
	err = c.change(ctx, cfg, func(record *Record) error {
		for i, entry := range record.Entries {
			if entry.Path != resolved && !fsx.Within(resolved, entry.Path) {
				continue
			}
			if size, modified, dir, err := measure(entry.Path); err == nil {
				record.Entries[i].Size, record.Entries[i].Modified, record.Entries[i].Dir = size, modified, dir
			}
		}
		return nil
	})
	return err == nil, err
}

// Stops tracking the path without deleting it. How many entries went
func (c *Cleanup) Forget(ctx context.Context, cfg *config.Config, path string) (int, error) {
	resolved := fsx.Resolved(fsx.ExpandHome(path))
	removed := 0
	err := c.change(ctx, cfg, func(record *Record) error {
		before := len(record.Entries)
		record.Entries = slices.DeleteFunc(record.Entries, func(e Entry) bool { return e.Path == resolved || fsx.Resolved(e.Path) == resolved })
		removed = before - len(record.Entries)
		return nil
	})
	if err != nil {
		return 0, err
	}
	if removed > 0 {
		c.Log(cfg, fmt.Sprintf("FORGOT: %s (%d entries)", resolved, removed))
	}
	return removed, nil
}

// A size as a user reads it, with one decimal in B, KB, MB, GB, TB or PB
func Size(n int64) string {
	value := float64(n)
	for _, unit := range []string{"B", "KB", "MB", "GB", "TB"} {
		if value < 1024 {
			return fmt.Sprintf("%.1f %s", value, unit)
		}
		value /= 1024
	}
	return fmt.Sprintf("%.1f PB", value)
}
