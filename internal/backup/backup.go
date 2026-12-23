// Package backup implements signed backup archives, quick state snapshots, scheduled backups,
// pre-update backups, integrity verification, and live-reloading restores.
package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	backupconfig "github.com/lotekrelay/icebath/v2/internal/backup/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// ProfileStore supplies profile queries and exclusive hold operations for Backup.
type ProfileStore interface {
	Names() ([]string, error)
	Exists(name string) bool
	Hold(names []string, window string, others bool, work func() error) (int, error)
}

// ScheduleState reports whether scheduled execution is active in this process.
type ScheduleState interface {
	HasScheduled() bool
}

// Kind classifies how a path is handled by backups, snapshots, and restores.
type Kind int

const (
	// Data is included only in full archives (for example, skills or logs) and can be excluded via settings.
	Data Kind = iota
	// State is included in all backups, including snapshots and pre-update backups.
	State
	// Secret holds credentials (for example, API keys or chat app sessions); excluded from bare archives
	// and always restored with 0600 permissions.
	Secret
	// Never is excluded from all backups and never overwritten on restore (caches, locks, sockets, local keys).
	Never
)

// String returns the manifest string label for k.
func (k Kind) String() string {
	switch k {
	case State:
		return "state"
	case Secret:
		return "secret"
	case Never:
		return "never"
	}
	return "data"
}

// kindOf parses a manifest kind string, defaulting unknown values to Data.
func kindOf(word string) Kind {
	switch word {
	case "state":
		return State
	case "secret":
		return Secret
	case "never":
		return Never
	}
	return Data
}

// Kept declares a file or directory tree managed by a feature for backup classification.
// More specific subpaths override broader parent rules.
type Kept struct {
	// Slash-separated path relative to the profile directory, the shared root (when Shared is true),
	// or an absolute/tilde-prefixed external path. Supports '*' single-segment wildcards.
	Path   string
	Shared bool
	Kind   Kind
	// Database marks a SQLite database (or directory of databases) to copy via SQLite online backup,
	// verify before restore, and restore into the live file in place.
	Database bool
	// Title is the user-facing category name shown in content previews and exclusion settings.
	Title string
	// Mixed indicates a non-database file containing both credentials and configuration,
	// scrubbed/rekeyed via Scrubber during bare archive backup/restore.
	Mixed bool
}

// Scope identifies which profiles and shared data were overwritten by a restore.
type Scope struct {
	Profiles []string
	Shared   bool
}

// Has reports whether profile is included in s.
func (s Scope) Has(profile string) bool {
	return slices.Contains(s.Profiles, profile)
}

type Registrant interface {
	// Keeps returns the backup rules for cfg's profile (must be fast and avoid I/O).
	Keeps(cfg *config.Config) []Kept
}

// Checker performs feature-level validation on SQLite databases beyond SQLite's own integrity check.
type Checker interface {
	// Check returns a problem description if the database at path is invalid for cfg, or "" if valid.
	Check(ctx context.Context, cfg *config.Config, at Kept, path string) string
}

// Restorer coordinates closing and reloading open handles around a restore.
type Restorer interface {
	// Release closes databases and pauses file writes for scope before files are overwritten.
	Release(scope Scope) error
	// Restored reopens databases and reloads state after a local or cross-process restore overwrites scope.
	Restored(scope Scope) error
}

// Holder keeps a store of several files that must agree with each other whole while a backup or a snapshot copies it and while a
// restore puts it back, with the store's own cross-process lock: without it, a writer (or a garbage collection) between two of the files
// leaves a copy, or a restored store, that holds files that never were together.
type Holder interface {
	// Hold takes the lock that keeps the files under every Kept this registrant's Keeps returned for cfg's profile from changing, and
	// returns what lets it go: all of them in one part (the profile, or the shared folder when at.Shared) are one store, and at is one of
	// them. The backup lists the store's files afresh and copies them while it holds the lock, and a restore puts them in place while it
	// holds it; neither calls anything that takes it meanwhile. An error leaves the store out of the copy, or as it was on this computer,
	// with the error as the reason for each of its files.
	Hold(ctx context.Context, cfg *config.Config, at Kept) (release func(), err error)
}

// Healer repairs field-level damage an update did to a feature's files, comparing them with the pre-update snapshot.
type Healer interface {
	// Heal compares cfg's profile files with earlier, which reads a profile-relative file from the pre-update snapshot (fs.ErrNotExist
	// when the snapshot lacks it), repairs them, and returns lines that tell the user what it restored.
	Heal(ctx context.Context, cfg *config.Config, earlier func(rel string) ([]byte, error)) ([]string, error)
}

// Scrubber strips and restores embedded credentials inside Mixed files.
type Scrubber interface {
	// Scrub returns data with credentials removed for secret-free archives. When the credentials cannot be removed it returns an error
	// that tells the user why and what to fix, and the file stays out of the archive.
	Scrub(cfg *config.Config, at Kept, data []byte) ([]byte, error)
	// Rekey merges credentials from live into restored data when restoring a secret-free archive.
	Rekey(cfg *config.Config, at Kept, data, live []byte) []byte
}

// Counter counts domain records in a database so restores can warn when record counts shrink.
type Counter interface {
	// Count returns the record count and plural noun for the database at path, or false if uncountable.
	Count(ctx context.Context, at Kept, path string) (int64, string, bool)
}

type Registry struct {
	registrants []Registrant
	// host is the owning Backup instance, or nil on standalone registries.
	host *Backup
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host returns the owning Backup instance for plugins registered through this registry.
func (r *Registry) Host() *Backup {
	return r.host
}

func (r *Registry) Keeps(cfg *config.Config) []Kept {
	var kept []Kept
	for _, registrant := range r.registrants {
		kept = append(kept, registrant.Keeps(cfg)...)
	}
	return kept
}

// all returns all leaf registrants, flattening nested registries.
func (r *Registry) all() []Registrant {
	var out []Registrant
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, nested.all()...)
			continue
		}
		out = append(out, registrant)
	}
	return out
}

// capable returns all registrants implementing T across nested registries.
func capable[T any](r *Registry) []T {
	var out []T
	for _, registrant := range r.all() {
		if found, ok := registrant.(T); ok {
			out = append(out, found)
		}
	}
	return out
}

// ErrBusy is returned when another backup or restore operation already holds the lock.
var ErrBusy = errors.New("Another backup or restore is already running. Try again once it finishes.")

// busyWait bounds how long interactive backup/restore requests wait on an active lock.
const busyWait = 250 * time.Millisecond

// Backup manages archives, snapshots, schedules, pre-update backups, verification, and restores.
type Backup struct {
	Registry
	config   *config.Config
	profiles ProfileStore
	runner   ScheduleState

	// holding counts the backups and restores of this process that hold the backup lock; within counts the profile holds those
	// restores run themselves, which must not refuse their own work.
	holding, within atomic.Int32

	mu sync.Mutex
	// seen tracks the timestamp of the last restore marker processed by this process.
	seen int64
	// marked records whether the initial restore marker check has completed.
	marked bool

	// uploading keeps two UploadPart calls from writing one upload at once.
	uploading sync.Mutex
}

func New(cfg *config.Config, pr ProfileStore, rn ScheduleState) *Backup {
	b := &Backup{config: cfg, profiles: pr, runner: rn}
	b.Registry.host = b
	backupconfig.Register(cfg, b.leftOut)
	return b
}

// Register attaches a registrant to the Backup host.
func (b *Backup) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = b
	}
	b.Registry.Register(registrant)
}

// tick is the polling interval for cross-process restore markers and scheduled backups.
const tick = 5 * time.Second

// Tend periodically checks for cross-process restores, runs due scheduled backups and removes expired uploads until ctx is canceled.
func (b *Backup) Tend(ctx context.Context) error {
	var swept time.Time
	for {
		timer := time.NewTimer(tick)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		b.takeUp()
		b.scheduled(ctx)
		if time.Since(swept) >= uploadSweep {
			b.sweepUploads()
			swept = time.Now()
		}
	}
}

// leftOut returns sorted config options for Data titles that can be excluded from archives.
func (b *Backup) leftOut(values *config.Config) []config.Option {
	var options []config.Option
	for _, kept := range b.Keeps(values) {
		if kept.Kind != Data || kept.Title == "" || slices.ContainsFunc(options, func(o config.Option) bool { return o.Value == kept.Title }) {
			continue
		}
		options = append(options, config.Option{Value: kept.Title, Title: kept.Title})
	}
	slices.SortFunc(options, func(a, c config.Option) int { return strings.Compare(a.Title, c.Title) })
	return options
}

// root returns the shared icebath configuration directory.
func (b *Backup) root() string {
	return b.config.Dir()
}

// own returns the internal backups metadata directory for signing keys, locks, marks, and default archives.
func (b *Backup) own() string {
	return filepath.Join(b.root(), "backups")
}

// Folder returns the configured directory for backup archives.
func (b *Backup) Folder() string {
	return b.config.GetPath(backupconfig.Folder)
}

// SnapshotFolder returns the directory where quick snapshots are stored.
func (b *Backup) SnapshotFolder() string {
	return filepath.Join(b.root(), "state-snapshots")
}

// Outside returns backup directories located outside the main icebath directory (for uninstall cleanup prompts).
func (b *Backup) Outside() []string {
	folder := b.Folder()
	if fsx.Within(fsx.Resolved(folder), fsx.Resolved(b.root())) {
		return nil
	}
	if _, err := os.Stat(folder); err != nil {
		return nil
	}
	return []string{folder}
}

// exclusive runs work under the cross-process backup lock, returning ErrBusy if wait expires.
func (b *Backup) exclusive(ctx context.Context, wait time.Duration, work func() error) error {
	if err := os.MkdirAll(b.own(), 0o700); err != nil {
		return err
	}
	release, err := fsx.Lock(ctx, b.lockPath(), wait)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return ErrBusy
	}
	if err != nil {
		return err
	}
	defer release()
	b.holding.Add(1)
	defer b.holding.Add(-1)
	return work()
}

// lockPath returns the cross-process backup lock file.
func (b *Backup) lockPath() string {
	return filepath.Join(b.own(), ".backup.lock")
}

// profileNames lists all profile names known to the profile store.
func (b *Backup) profileNames() ([]string, error) {
	return b.profiles.Names()
}

// profileExists reports whether name exists in the profile store.
func (b *Backup) profileExists(name string) bool {
	return b.profiles.Exists(name)
}

// hold runs work under the profile hold for names. The hold's own checks run marked as this process's own, so the backup lock this
// process holds does not refuse them; work itself runs unmarked, so anything else asking meanwhile hears that a restore runs.
func (b *Backup) hold(names []string, window string, others bool, work func() error) (int, error) {
	b.within.Add(1)
	marked := true
	defer func() {
		if marked {
			b.within.Add(-1)
		}
	}()
	return b.profiles.Hold(names, window, others, func() error {
		marked = false
		b.within.Add(-1)
		return work()
	})
}

// busy returns why profiles must not be deleted or wiped right now: a backup or restore of this or another process holds the backup
// lock and is copying them. It returns empty when no backup runs.
func (b *Backup) busy() string {
	const running = "A backup is running. Try again once it finishes."
	if b.holding.Load() > 0 {
		if b.within.Load() > 0 {
			return ""
		}
		return running
	}
	if locked, err := fsx.Locked(b.lockPath()); err == nil && locked {
		return running
	}
	return ""
}

// Profiles reports a running backup to profile operations, so neither a delete nor a data wipe removes a profile while a backup copies
// it.
type Profiles struct {
	Backup *Backup
}

// Delete keeps backups when a profile is deleted: they are the way back to it.
func (Profiles) Delete(string) error { return nil }

// Holds returns why profile cannot be removed while a backup runs, or empty.
func (p Profiles) Holds(string) string { return p.Backup.busy() }

// Temporary staging filename patterns stamped with the owning process PID.
var (
	archiveName = lazyRegexp(`^\.icebath-backup-([0-9]+)-.+\.partial$`)
	stageName   = lazyRegexp(`^\.icebath-backup-([0-9]+)-stage-[0-9]+$`)
	partialName = lazyRegexp(`^\..+\.([0-9]+)\.partial$`)
	stagedName  = lazyRegexp(`^\..*\.([0-9]+)-[0-9]+\.restore(?:-wal|-shm|-journal)?$`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// sweepLeft removes abandoned temporary files in dir belonging to the current process or exited PIDs.
func sweepLeft(dir string, names ...*regexp.Regexp) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		for _, name := range names {
			found := name.FindStringSubmatch(entry.Name())
			if found == nil {
				continue
			}
			if pid, err := strconv.Atoi(found[1]); err == nil && (pid == os.Getpid() || proc.Gone(pid)) {
				os.RemoveAll(filepath.Join(dir, entry.Name()))
			}
			break
		}
	}
}
