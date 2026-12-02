// Package update is icebath updating itself: the look for a newer version of the channel an install follows, the update that puts it in
// place by a release or by the source checkout the program was built in, the other icebath processes of the install handed over to it,
// the records each update leaves, and what the new program owes at its first start
package update

import (
	"context"
	"path/filepath"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/packages"
	updatesconfig "github.com/nickheyer/icebath/v2/internal/update/config"
)

// What befalls the updates of an install, as the windows follow it
type Event struct {
	Kind string
	// What happened, in a sentence or two a person reads
	Text string
	// Version it concerns, such as the one found or installed
	Version string
	// Update it is of, empty for none
	Update string
	// Deadline it speaks of, such as when a window closes, zero for none
	Until time.Time
	At    time.Time
}

// Kinds of events
const (
	// A newer version of the channel was found
	Offered = "offered"
	// An update began in this process
	Started = "started"
	// A step of the update going on in this process
	Stepped = "step"
	// The new program is in place
	Changed = "changed"
	// The update is over
	Done = "done"
	// The update failed, nothing changed or only what it says
	Failed = "failed"
	// An update of another process told this process something: to wait, to end, or what it put in place
	Heard = "heard"
	// The new program ran for the first time and settled what the update owed
	Completed = "completed"
)

// Pause between the looks of a process at whether a newer version is due to be looked for, and at what an update still owes
const tick = 10 * time.Minute

// The updates of the install this process runs: the look for new versions, one update at a time, their records and what they owe
type Updater struct {
	config   *config.Config
	packages *packages.Packages
	backups  *backup.Backup

	mu sync.Mutex
	// This process among the icebath processes of this user, nil before Attend
	here *install.Presence
	// The update this process runs now, nil when none does
	current *run
	// Streams that follow what befalls the updates, each closed when its follower leaves
	followers map[chan Event]struct{}
	// What runs a program with sudo as it can run here, asking the sudo password of whoever sits at a window where sudo needs one; nil
	// before Sudoing, when sudo asks for none
	sudo func(ctx context.Context, cfg *config.Config, argv []string) ([]string, string, error)

	ctx    context.Context
	cancel context.CancelFunc
	group  sync.WaitGroup
}

func New(cfg *config.Config, pk *packages.Packages, bk *backup.Backup) *Updater {
	updatesconfig.Register(cfg)
	u := &Updater{config: cfg, packages: pk, backups: bk, followers: map[chan Event]struct{}{}}
	u.ctx, u.cancel = context.WithCancel(context.Background())
	return u
}

// Hands the updater what runs a program with sudo as it can run here, such as a restart of a server the system's own service manager runs,
// asking the sudo password of whoever sits at a window where sudo needs one
func (u *Updater) Sudoing(sudo func(ctx context.Context, cfg *config.Config, argv []string) ([]string, string, error)) {
	u.sudo = sudo
}

// Knows this process among the icebath processes of this user, and starts the work of the updates of its install: what an earlier update
// left part way or still owes, or what a program put in place without one owes, then the look for a newer version every little while, and
// what other updates tell this process passed on to its windows
func (u *Updater) Attend(here *install.Presence) {
	u.mu.Lock()
	u.here = here
	u.mu.Unlock()
	u.group.Add(2)
	go func() {
		defer u.group.Done()
		u.recover(u.ctx)
		u.notice(u.ctx)
		u.complete(u.ctx)
		u.looking(u.ctx)
	}()
	go func() {
		defer u.group.Done()
		u.relay(u.ctx, here)
	}()
}

// Stops the work of the updates, waiting for it; an update going on in this process ends with what it was doing undone where it can be
func (u *Updater) Close() error {
	u.cancel()
	u.group.Wait()
	return nil
}

// This process in the record of the icebath processes, nil before Attend
func (u *Updater) presence() *install.Presence {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.here
}

// Folder of the records of updates in the settings folder: receipts, the update log and the completion each install owes
func (u *Updater) records() string {
	return filepath.Join(u.config.Dir(), "updates")
}

// Folder this install's updates share with every other process of the install, whatever its settings folder: the lock, the swap journal,
// the last look for a newer version
func shared(id string) string {
	return filepath.Join(install.Cache(), "installs", id)
}

// Folder the updates of this process's install share with its other processes
func Shared() string {
	return shared(install.ID())
}

// Every few minutes looks for a newer version when one is due and settles what an earlier update still owes, until the context ends
func (u *Updater) looking(ctx context.Context) {
	for {
		u.lookIfDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(tick):
		}
		u.complete(ctx)
	}
}

// Passes what other updates told this process on to its windows, until the context ends
func (u *Updater) relay(ctx context.Context, here *install.Presence) {
	_, changed := here.Heard()
	for {
		select {
		case <-ctx.Done():
			return
		case <-changed:
		}
		var told install.Told
		told, changed = here.Heard()
		u.emit(Event{Kind: Heard, Text: told.Words, Until: told.Until})
	}
}

// Tells every follower of the updates what happened, dropping it for one that keeps none of the last ones read
func (u *Updater) emit(event Event) {
	if event.At.IsZero() {
		event.At = time.Now()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	for follower := range u.followers {
		select {
		case follower <- event:
		default:
		}
	}
}

// Follows what befalls the updates until the context ends, when the channel closes
func (u *Updater) Follow(ctx context.Context) <-chan Event {
	events := make(chan Event, 64)
	u.mu.Lock()
	u.followers[events] = struct{}{}
	u.mu.Unlock()
	context.AfterFunc(ctx, func() {
		u.mu.Lock()
		delete(u.followers, events)
		close(events)
		u.mu.Unlock()
	})
	return events
}

// What was told this process last by an update of another, as an event; false when nothing was
func (u *Updater) Told() (Event, bool) {
	here := u.presence()
	if here == nil {
		return Event{}, false
	}
	told, _ := here.Heard()
	if told.Words == "" {
		return Event{}, false
	}
	return Event{Kind: Heard, Text: told.Words, Until: told.Until}, true
}
