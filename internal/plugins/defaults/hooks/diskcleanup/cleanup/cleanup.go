// Package cleanup tracks temporary agent-created files per profile and safely deletes expired entries.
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
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/logx"
)

// File and directory names for the disk cleanup tracking store, backup, lock, and audit log.
const (
	Folder  = "disk-cleanup"
	File    = "tracked.json"
	copied  = "tracked.json.bak"
	lock    = "tracked.json.lock"
	LogFile = "cleanup.log"
)

// held is the lock timeout when updating the tracking record.
const held = 30 * time.Second

// Tracked file categories.
const (
	Temp       = "temp"
	Test       = "test"
	Research   = "research"
	Download   = "download"
	Browser    = "chrome-profile"
	CronOutput = "cron-output"
	Other      = "other"
)

// Categories lists all valid tracked file categories.
var Categories = []string{Temp, Test, Research, Download, Browser, CronOutput, Other}

// Entry represents a single tracked file or directory.
type Entry struct {
	// Resolved path with symlinks expanded.
	Path     string    `json:"path"`
	At       time.Time `json:"timestamp"`
	Category string    `json:"category"`
	// Byte size when last recorded (recursive for directories).
	Size int64 `json:"size"`
	Dir  bool  `json:"dir,omitempty"`
	// Last modification timestamp recorded by icebath. User edits bump mtime and prevent deletion.
	Modified time.Time `json:"modified"`
	// Allowed root directory under which the path was tracked.
	Root string `json:"root"`
	// Creating tool name, or "manual" for user-tracked paths.
	By      string `json:"by,omitempty"`
	Session string `json:"session,omitempty"`
}

// Run summarizes the results of a cleanup pass.
type Run struct {
	At time.Time `json:"at"`
	// Trigger source: session_end, schedule, or person.
	Why     string `json:"why"`
	Deleted int    `json:"deleted"`
	Folders int    `json:"folders"`
	Freed   int64  `json:"freed"`
	// Paths skipped and untracked with explanations.
	Kept []string `json:"kept,omitempty"`
	// Deletion error descriptions.
	Errors []string `json:"errors,omitempty"`
}

// Record stores tracked entries and cumulative cleanup statistics for a profile.
type Record struct {
	Entries   []Entry   `json:"entries"`
	Freed     int64     `json:"freed"`
	Deleted   int       `json:"deleted"`
	Last      *Run      `json:"last,omitempty"`
	Scheduled time.Time `json:"scheduled,omitzero"`
}

// Cleanup manages tracked file records and cleanup execution across profiles.
type Cleanup struct {
	config *config.Config
	// Backup registry used to identify protected profile files.
	kept *backup.Backup
	mu   sync.Mutex
	// Profiles currently running cleanup.
	running map[string]bool
	// Open audit log files keyed by log path.
	logs map[string]*logx.File
	// Profiles with a corrupt tracking file restored or reset since startup.
	mended map[string]Mend
}

// Mend records recovery details when a tracking file fails to parse.
type Mend struct {
	At time.Time
	// True if restored from backup, false if reset empty.
	Copy bool
}

func New(cfg *config.Config, kept *backup.Backup) *Cleanup {
	return &Cleanup{config: cfg, kept: kept, running: map[string]bool{}, logs: map[string]*logx.File{}, mended: map[string]Mend{}}
}

// Dir returns the disk cleanup directory for the active profile.
func Dir(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), Folder)
}

// Path returns the tracking JSON file path for the active profile.
func Path(cfg *config.Config) string {
	return filepath.Join(Dir(cfg), File)
}

// LogPath returns the audit log path for the active profile.
func LogPath(cfg *config.Config) string {
	return filepath.Join(Dir(cfg), LogFile)
}

// Log appends a timestamped, redacted entry to the profile's cleanup audit log.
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

// Evict closes and removes any cached audit log file and mend record for profile on profile stop, move, or delete.
func (c *Cleanup) Evict(profile string) error {
	if profile == "" {
		return nil
	}
	cfg := c.config.In(profile)
	logPath := LogPath(cfg)
	dirPrefix := Dir(cfg) + string(filepath.Separator)
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.mended, profile)
	var errs []error
	for path, file := range c.logs {
		if path == logPath || strings.HasPrefix(path, dirPrefix) {
			errs = append(errs, file.Close())
			delete(c.logs, path)
		}
	}
	return errors.Join(errs...)
}

// Close closes all open audit log files.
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

// parse decodes a tracking JSON file, stripping any UTF-8 BOM.
func parse(data []byte) (Record, bool) {
	// Strip optional UTF-8 BOM.
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	var record Record
	if err := json.Unmarshal(data, &record); err != nil {
		return Record{}, false
	}
	return record, true
}

// Load reads the profile's tracking record, falling back to the backup file or an empty record on corruption.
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
			c.Log(cfg, "WARN: tracked.json corrupted, restored from .bak")
			c.mend(cfg, true)
			return record, nil
		}
	}
	c.Log(cfg, "WARN: tracked.json corrupted with no backup, starting fresh")
	c.mend(cfg, false)
	return Record{}, nil
}

func (c *Cleanup) mend(cfg *config.Config, copy bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mended[cfg.Profile()] = Mend{At: time.Now(), Copy: copy}
}

// Mended returns recovery metadata if the profile's tracking file was repaired since startup.
func (c *Cleanup) Mended(profile string) (Mend, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.mended[profile]
	return m, ok
}

// save writes record atomically after copying any existing file to .bak.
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

// change acquires the cross-process lock, loads the record, applies change, and saves the result.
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

// Writable verifies that the profile's disk cleanup directory can be created and written to.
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

// measure returns the byte size, latest modification time, and directory flag for path.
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

// Track adds or updates a path in the profile's tracking record, rejecting missing, out-of-bounds, or protected paths.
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
		c.Log(cfg, fmt.Sprintf("REJECT: %s (outside allowed cleanup directories)", resolved))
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

// Refresh updates stored size and mtime for a tracked path after an agent tool writes to it.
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

// Forget removes matching entries from tracking without deleting files and returns the removed count.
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

// Size formats a byte count using binary units (B, KB, MB, GB, TB, PB).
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
