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
	"sync/atomic"
	"time"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
	running map[string]*sweeping
	// Root context canceled by Close, bounding background sweeps such as post-turn cleanup.
	root context.Context
	stop context.CancelFunc
	// Held for reading by every write below a profile's cleanup folder, and for writing while profile folders are moved or deleted
	// (Freeze), so no write lands in a folder that is on its way out and none recreates one that is gone.
	writes sync.RWMutex
	frozen atomic.Bool
	// Reports that a profile's folder is being moved or deleted, so no sweep starts for it. Nil when nothing asks.
	moving atomic.Pointer[func(profile string) bool]
	// Open audit log files keyed by log path.
	logs map[string]*logx.File
	// Set once Close has closed the audit logs: nothing is written below a cleanup folder after that, so a line or a record that
	// comes late neither opens a log again nor makes a folder again.
	shut bool
	// Profiles with a corrupt tracking file restored or reset since startup.
	mended map[string]Mend
}

// Mend records recovery details when a tracking file fails to parse.
type Mend struct {
	At time.Time
	// True if restored from backup, false if reset empty.
	Copy bool
}

// sweeping tracks an in-flight cleanup pass with its cancel function and completion channel.
type sweeping struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func New(cfg *config.Config, kept *backup.Backup) *Cleanup {
	root, stop := context.WithCancel(context.Background())
	return &Cleanup{config: cfg, kept: kept, running: map[string]*sweeping{}, logs: map[string]*logx.File{}, mended: map[string]Mend{},
		root: root, stop: stop}
}

// Context returns the context that ends when the cleanup closes, for a sweep that no request and no service bounds.
func (c *Cleanup) Context() context.Context { return c.root }

// Moving registers a check for profiles currently being moved or deleted (profile.Registry.Halted) so new sweeps skip them.
func (c *Cleanup) Moving(moving func(profile string) bool) {
	c.moving.Store(&moving)
}

// haltWait bounds how long Halt waits for a canceled sweep to end, as the other features wait for their work on a profile stop.
var haltWait = 30 * time.Second

// ErrSlow is returned by Halt when a canceled sweep has not ended in time.
var ErrSlow = errors.New("Disk cleanup did not stop in time. Try again in a moment.")

// Halt cancels the sweep running for profile and waits for it to end, so a profile's folder is not moved or deleted under a sweep that
// still writes its record there. The sweep saves what it deleted so far before it ends.
func (c *Cleanup) Halt(profile string) error {
	c.mu.Lock()
	active := c.running[profile]
	c.mu.Unlock()
	if active == nil {
		return nil
	}
	active.cancel()
	timer := time.NewTimer(haltWait)
	defer timer.Stop()
	select {
	case <-active.done:
		return nil
	case <-timer.C:
		return ErrSlow
	}
}

// Cancel stops active sweeps for profile (or all profiles when empty) without waiting for them to finish, returning how many were signaled.
func (c *Cleanup) Cancel(profile string) int {
	c.mu.Lock()
	var list []*sweeping
	for name, active := range c.running {
		if profile == "" || name == profile {
			list = append(list, active)
		}
	}
	c.mu.Unlock()
	for _, active := range list {
		active.cancel()
	}
	return len(list)
}

// Busy reports whether a sweep is running for profile.
func (c *Cleanup) Busy(profile string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.running[profile] != nil
}

// Freeze blocks new writes under cleanup folders until the returned function is called, waiting for active writes to finish first.
// Profile moves and deletions run under Freeze.
func (c *Cleanup) Freeze() (release func()) {
	c.writes.Lock()
	c.frozen.Store(true)
	return sync.OnceFunc(func() {
		c.frozen.Store(false)
		c.writes.Unlock()
	})
}

// ErrGone is returned when writing for a profile with a missing directory so late writes never recreate deleted or renamed folders.
var ErrGone = errors.New("This profile's folder no longer exists, so disk cleanup wrote nothing for it.")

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

// Log appends a timestamped, redacted entry to the profile's cleanup audit log. Like every write below a profile's cleanup folder it
// waits out a move or deletion of profile folders (Freeze), and it writes nothing for a profile whose folder is gone or once the
// cleanup has closed, so a line that comes late never makes a folder again.
func (c *Cleanup) Log(cfg *config.Config, message string) {
	c.writes.RLock()
	defer c.writes.RUnlock()
	c.logHeld(cfg, message)
}

// logHeld is Log for a caller that already holds c.writes, or that runs under Freeze.
func (c *Cleanup) logHeld(cfg *config.Config, message string) {
	profile := cfg.Profile()
	if !fsx.IsDir(cfg.ProfileDir(profile)) {
		return
	}
	// A profile on its way to being moved or deleted has had its logs closed (CloseLogs), and no handle is left open on its folder
	// again: the line is written and the file closed.
	moving := c.moving.Load()
	leaving := moving != nil && (*moving)(profile)
	path := LogPath(cfg)
	// The line is written under the lock Close and CloseLogs close the files under, so none lands in a file after it was closed.
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.shut {
		return
	}
	file := c.logs[path]
	if file == nil {
		file = logs.File(cfg, path)
		if !leaving {
			c.logs[path] = file
		}
	}
	file.Write([]byte("[" + time.Now().UTC().Format(time.DateTime) + "] " + redact.Logged(message) + "\n"))
	if leaving {
		file.Close()
		delete(c.logs, path)
	}
}

// closed reports whether Close has closed the audit logs.
func (c *Cleanup) closed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.shut
}

// CloseLogs closes any open audit log handles under profile without discarding its mend record.
func (c *Cleanup) CloseLogs(profile string) error {
	cfg := c.config.In(profile)
	logPath := LogPath(cfg)
	dirPrefix := Dir(cfg) + string(filepath.Separator)
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closeLogsLocked(logPath, dirPrefix)
}

// closeLogsLocked closes and removes audit log handles matching logPath or under dirPrefix. Caller holds c.mu.
func (c *Cleanup) closeLogsLocked(logPath, dirPrefix string) error {
	var errs []error
	for path, file := range c.logs {
		if path == logPath || strings.HasPrefix(path, dirPrefix) {
			errs = append(errs, file.Close())
			delete(c.logs, path)
		}
	}
	return errors.Join(errs...)
}

// Evict closes and removes any cached audit log file and mend record for profile on profile move or delete.
func (c *Cleanup) Evict(profile string) error {
	cfg := c.config.In(profile)
	logPath := LogPath(cfg)
	dirPrefix := Dir(cfg) + string(filepath.Separator)
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.mended, profile)
	return c.closeLogsLocked(logPath, dirPrefix)
}

// Rename re-roots profile-scoped tracked entries and transfers mend metadata when a profile is renamed from old to renamed.
func (c *Cleanup) Rename(ctx context.Context, old, renamed string) ([]string, error) {
	if old == "" || renamed == "" || old == renamed {
		return nil, nil
	}
	newCfg := c.config.In(renamed)
	was := filepath.Join(fsx.Resolved(filepath.Dir(c.config.ProfileDir(renamed))), old)
	now := profileDir(newCfg)
	kept := 0
	var err error
	if fsx.Exists(Path(newCfg)) {
		rewrite := func(record *Record) error {
			for i := range record.Entries {
				if record.Entries[i].Root != was {
					continue
				}
				rel, relErr := filepath.Rel(was, record.Entries[i].Path)
				if relErr != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
					continue
				}
				record.Entries[i].Root = now
				record.Entries[i].Path = filepath.Join(now, rel)
				kept++
			}
			return nil
		}
		if c.frozen.Load() {
			err = c.changeLocked(ctx, newCfg, rewrite)
		} else {
			err = c.change(ctx, newCfg, rewrite)
		}
	}
	c.mu.Lock()
	if mend, ok := c.mended[old]; ok {
		c.mended[renamed] = mend
		delete(c.mended, old)
	}
	c.mu.Unlock()
	evictErr := c.Evict(old)
	var lines []string
	if kept > 0 {
		lines = append(lines, "Kept "+strs.Count(kept, "tracked cleanup path")+".")
	}
	return lines, errors.Join(err, evictErr)
}

// Close stops every sweep, waits for each to save what it did, and closes all open audit log files. Nothing is written below a
// cleanup folder once it returns: a write in flight ends first, within the same limit, and one that comes later writes nothing.
func (c *Cleanup) Close() error {
	c.stop()
	c.mu.Lock()
	var active []*sweeping
	for _, one := range c.running {
		active = append(active, one)
	}
	c.mu.Unlock()
	limit := time.Now().Add(haltWait)
	deadline := time.NewTimer(haltWait)
	defer deadline.Stop()
wait:
	for _, one := range active {
		select {
		case <-one.done:
		case <-deadline.C:
			break wait
		}
	}
	// Every write below a cleanup folder holds c.writes for reading, so holding it for writing waits for the ones in flight.
	waited := c.writes.TryLock()
	for !waited && time.Now().Before(limit) {
		time.Sleep(time.Millisecond)
		waited = c.writes.TryLock()
	}
	if waited {
		defer c.writes.Unlock()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.shut = true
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
	return c.load(cfg, false)
}

// load is Load for a caller that says whether it already holds c.writes or runs under Freeze, as a record read to be changed is,
// so that the audit line about a corrupt file is written without taking the lock a second time.
func (c *Cleanup) load(cfg *config.Config, held bool) (Record, error) {
	warn := c.Log
	if held {
		warn = c.logHeld
	}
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
			warn(cfg, "WARN: tracked.json corrupted, restored from .bak")
			c.mend(cfg, true)
			return record, nil
		}
	}
	warn(cfg, "WARN: tracked.json corrupted with no backup, starting fresh")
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
	// Acquires the write read-lock and checks directory existence first because lock and save create missing folders.
	// Profile moves and deletions acquire the exclusive Freeze lock, so the directory cannot disappear mid-write.
	c.writes.RLock()
	defer c.writes.RUnlock()
	return c.changeLocked(ctx, cfg, change)
}

// changeLocked performs change without acquiring c.writes, for profile operations already running under Freeze.
func (c *Cleanup) changeLocked(ctx context.Context, cfg *config.Config, change func(record *Record) error) error {
	if c.closed() {
		return ErrClosed
	}
	if !fsx.IsDir(cfg.ProfileDir(cfg.Profile())) {
		return ErrGone
	}
	release, err := fsx.Lock(ctx, filepath.Join(Dir(cfg), lock), held)
	if err != nil {
		return err
	}
	defer release()
	record, err := c.load(cfg, true)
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
	// A profile that is gone is not made again by a check.
	if !fsx.IsDir(cfg.ProfileDir(cfg.Profile())) {
		return ErrGone
	}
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
