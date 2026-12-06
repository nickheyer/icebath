// Backup and restore of an installation: full backups of every profile or some into one signed archive, quick snapshots of what icebath
// can't work without, the backups taken on a schedule and before an update, their verification, and their restore into this
// installation or another, every running icebath of this computer taking the restored files up again. What each feature keeps, and what
// of it a backup holds, the feature says through a registrant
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
	"time"

	backupconfig "github.com/nickheyer/icebath/v2/internal/backup/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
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

// What a backup does with what a feature keeps
type Kind int

const (
	// Full backups only: what the feature made or the user put there, such as skills or logs, and what no entry names
	Data Kind = iota
	// Every backup, the quick snapshots and the one before an update among them: what the feature can't work without
	State
	// Credentials, such as a key or the session of a chat app: every backup that stays on this computer, a full backup only while Keys and
	// passwords is on. Restored for the owner alone
	Secret
	// No backup, and a restore never writes over it: caches, programs fetched again, locks, sockets, what only this computer's processes
	// read, and keys no one should carry off by accident, such as one kept beside the store it opens
	Never
)

// Word a manifest names the kind by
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

// Kind a manifest names by the word, data for a word it does not know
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

// A file or folder a feature keeps. A folder holds everything below it. A more specific entry below it decides for what it names
type Kept struct {
	// Slash separated, below the profile's folder, or below the folder every profile shares when Shared. A whole path for a place outside
	// icebath's folder, kept under the user's home or where it is. A part of * stands for any one name
	Path   string
	Shared bool
	Kind   Kind
	// A SQLite database, or a folder of them: copied through SQLite while it is in use, checked before it is restored, restored into the
	// file in use so its holders keep it
	Database bool
	// What a user calls it, such as Sessions or File checkpoints: entries of kind Data with a title can be left out of archives in the
	// settings, and what a backup lists is said by these titles. Empty for what is listed with the feature's other files
	Title string
	// It holds credentials among what is no credential, such as keys among the settings: an archive without keys and passwords holds it
	// as the feature's Scrubber gives it
	Mixed bool
}

// What a restore wrote over: the profiles whose folders it restored, and whether what every profile shares
type Scope struct {
	Profiles []string
	Shared   bool
}

// Whether the scope names the profile
func (s Scope) Has(profile string) bool {
	return slices.Contains(s.Profiles, profile)
}

type Registrant interface {
	// What the feature keeps for the profile of the settings, what it keeps once for every profile marked Shared. Read quickly, no I/O
	Keeps(cfg *config.Config) []Kept
}

// Registrant that checks its databases beyond what SQLite finds of them, such as the tables a store needs
type Checker interface {
	// Why the database at the path, which is what at names (its path below its part as Keeps names it, whether it is shared, its title)
	// or a copy of it, can't be used for the profile of the settings. Empty when it can, and for what the feature does not keep
	Check(ctx context.Context, cfg *config.Config, at Kept, path string) string
}

// Registrant that holds what it keeps open or in memory
type Restorer interface {
	// Lets go of what the scope names before a restore in this icebath writes over it: closes its databases, stops writing its files
	Release(scope Scope) error
	// Takes up again what the scope names once a restore wrote over it, in this icebath or in another one of this computer: opens its
	// databases again, drops what it read of its files before
	Restored(scope Scope) error
}

// Registrant that keeps credentials inside files beside what is no credential, which it named Mixed
type Scrubber interface {
	// What the file, which is what at names, holds once the credentials in it are taken out, for an archive that holds none. The data as
	// it is for what the feature does not keep
	Scrub(cfg *config.Config, at Kept, data []byte) []byte
	// What the file of an archive without keys becomes once the credentials of the one in use, live, are put back where it holds none, so
	// a restore of it keeps the keys this computer has. The data as it is for what the feature does not keep
	Rekey(cfg *config.Config, at Kept, data, live []byte) []byte
}

// Registrant whose databases hold records a user counts, so a restore that leaves fewer says so
type Counter interface {
	// How many records the database at the path holds, which is what at names, and what they are in the plural. false for what the
	// feature does not keep, or a database that can't be counted
	Count(ctx context.Context, at Kept, path string) (int64, string, bool)
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Backup
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host the registry is nested in, through which plugins reach the backups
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

// Every registrant, those of nested registries in their place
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

// Every registrant with the ability, looked for in nested registries too
func capable[T any](r *Registry) []T {
	var out []T
	for _, registrant := range r.all() {
		if found, ok := registrant.(T); ok {
			out = append(out, found)
		}
	}
	return out
}

// Refusal of a backup or a restore while another one goes on in this icebath or another
var ErrBusy = errors.New("Another backup or restore is running. Try again once it finishes.")

// How long a backup or a restore asked for by a user waits for one going on
const busyWait = 250 * time.Millisecond

// The backups of every profile of this installation: the archives, the snapshots, the schedule, the backup before an update and the
// restores, of what every feature says it keeps
type Backup struct {
	Registry
	config   *config.Config
	profiles ProfileStore
	runner   ScheduleState

	mu sync.Mutex
	// Restore mark this icebath took up last, so a restore of another icebath is taken up once, and one of this icebath not again
	seen int64
	// The mark was read once, so the restores before this icebath started are not taken up as new
	marked bool
}

func New(cfg *config.Config, pr ProfileStore, rn ScheduleState) *Backup {
	b := &Backup{config: cfg, profiles: pr, runner: rn}
	b.Registry.host = b
	backupconfig.Register(cfg, b.leftOut)
	return b
}

// Adds a registrant. A registry nested in the host reaches it through Host
func (b *Backup) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = b
	}
	b.Registry.Register(registrant)
}

// Pause between looks at the restore mark and the schedule
const tick = 5 * time.Second

// The work of backups while icebath runs, which the service of backups does until the context ends: every few seconds the restores
// another icebath made are taken up, and a backup the schedule owes is taken
func (b *Backup) Tend(ctx context.Context) error {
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
	}
}

// What archives of the profile may leave out: the titles of what its features keep as data, each once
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

// Folder of the settings every profile shares, the root of the installation
func (b *Backup) root() string {
	return b.config.Dir()
}

// Folder icebath keeps what backups need beside the settings: the signing key, the restore mark, the record of the schedule, the lock of
// backups and restores, and the archives when Folder names no other
func (b *Backup) own() string {
	return filepath.Join(b.root(), "backups")
}

// Folder archives are written to and looked for in
func (b *Backup) Folder() string {
	return b.config.GetPath(backupconfig.Folder)
}

// Folder of the quick snapshots
func (b *Backup) SnapshotFolder() string {
	return filepath.Join(b.root(), "state-snapshots")
}

// Folders outside icebath's folder where this installation keeps backups, for an uninstall to offer removing or keeping: the folder of
// archives when the settings point it elsewhere. None while backups stay in icebath's folder, which goes with it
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

// Runs the work holding the lock of backups and restores every icebath of this computer takes, waiting up to wait for one going on:
// ErrBusy when it did not end in time
func (b *Backup) exclusive(ctx context.Context, wait time.Duration, work func() error) error {
	if err := os.MkdirAll(b.own(), 0o700); err != nil {
		return err
	}
	release, err := fsx.Lock(ctx, filepath.Join(b.own(), ".backup.lock"), wait)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return ErrBusy
	}
	if err != nil {
		return err
	}
	defer release()
	return work()
}

// Names of what a backup or a restore writes for a moment, each with the pid of the process that writes it. An archive is written into a
// folder a person chose, so the file it is written through and the folder the copies of its databases are taken in carry icebath's name, and
// nothing another program keeps there is ever taken for theirs. A snapshot being written, and a file a restore stages beside its place with
// the journals SQLite keeps of it, lie in folders of icebath's own
var (
	archiveName = regexp.MustCompile(`^\.icebath-backup-([0-9]+)-.+\.partial$`)
	stageName   = regexp.MustCompile(`^\.icebath-backup-([0-9]+)-stage-[0-9]+$`)
	partialName = regexp.MustCompile(`^\..+\.([0-9]+)\.partial$`)
	stagedName  = regexp.MustCompile(`^\..*\.([0-9]+)-[0-9]+\.restore(?:-wal|-shm|-journal)?$`)
)

// Removes from the folder what a backup or a restore cut short left there, by the names it writes for a moment: each whose process no longer
// runs, or is this one, which holds the lock of backups and restores and has not begun writing any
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
