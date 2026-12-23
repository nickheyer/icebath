// Package update manages self-updates, update checks, process handovers, recovery, and post-update tasks.
package update

import (
	"context"
	"path/filepath"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	updatesconfig "github.com/lotekrelay/icebath/v2/internal/update/config"
)

// Event reports an update lifecycle or progress event.
type Event struct {
	Kind string
	// User-facing summary of the event.
	Text string
	// Related release or build version.
	Version string
	// Related update ID, if any.
	Update string
	// Optional deadline, such as process exit timeout.
	Until time.Time
	At    time.Time
}

// Update event kinds.
const (
	// Newer version found.
	Offered = "offered"
	// Update started in this process.
	Started = "started"
	// Update step completed.
	Stepped = "step"
	// Transient progress of the running update, such as a download, replacing the previous one.
	Progressed = "status"
	// New binary placed on disk.
	Changed = "changed"
	// Update finished.
	Done = "done"
	// Update failed.
	Failed = "failed"
	// Notice received from another process update.
	Heard = "heard"
	// Post-update tasks completed on first startup.
	Completed = "completed"
	// Nothing stands: no newer version the last check found, or for a stream of this process's own notices no notice of another
	// process's update. A stream opens with it when nothing stands, and an offer that stood and is gone is retracted with it.
	None = "none"
)

// tick is the retry delay for due checks or post-update tasks that were held.
const tick = 10 * time.Minute

// Updater coordinates background update checks, self-updates, recovery, and post-update tasks.
type Updater struct {
	config   *config.Config
	packages *packages.Packages
	backups  *backup.Backup

	mu sync.Mutex
	// Current process registration, nil before Attend.
	here *install.Presence
	// Active update in this process, nil when idle.
	current *run
	// Active event subscribers, closed when canceled.
	followers map[chan Event]struct{}
	// sudo runs privileged commands (such as restarting system services), prompting when required.
	sudo func(ctx context.Context, cfg *config.Config, argv []string) ([]string, string, error)
	// restarting marks the coming process stop as a planned restart (handed over by the kernel), or nil.
	restarting func()
	// terminate stops a recorded background process and its children (handed over by the kernel), or nil.
	terminate func(cfg *config.Config, pid int, start int64, leaderFirst bool)
	// task restarts this server through the Windows scheduled task that runs it (handed over by the kernel), or nil.
	task func(ctx context.Context) (install.Unit, []string, error)
	// daemon rewrites the service definitions of this server's settings folder with its stop budget (handed over by the kernel), or nil.
	daemon *install.Daemon
	// signin asks the gh command for its sign-in token at most once per process; signedIn holds the answer.
	signin   sync.Once
	signedIn string
	// restarts holds the hand-overs a restart of this server needs and the restart waiting for work in progress, guarded by mu
	// (restart.go).
	restarts restarts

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

// Sudoing configures the helper used to run privileged commands with sudo.
func (u *Updater) Sudoing(sudo func(ctx context.Context, cfg *config.Config, argv []string) ([]string, string, error)) {
	u.sudo = sudo
}

// Terminating hands over what stops a recorded background process and its children, so a server a forced update had to kill does not
// leave running the processes its own shutdown would have stopped.
func (u *Updater) Terminating(stop func(cfg *config.Config, pid int, start int64, leaderFirst bool)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.terminate = stop
}

// Tasking hands over the restart of this server through the Windows scheduled task that runs it. A task has no restart of its own: the
// server leaves the restart mark its launcher reads and ends, and the launcher starts it again on the new version.
func (u *Updater) Tasking(restart func(ctx context.Context) (install.Unit, []string, error)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.task = restart
}

// Attend registers process presence and starts background recovery, post-update tasks, update checks, and event relaying.
func (u *Updater) Attend(here *install.Presence) {
	u.mu.Lock()
	u.here = here
	u.mu.Unlock()
	// An update run by another icebath process of this installation asks this server, when a service manager supervises it, to restart
	// itself onto the new build once its active work finishes.
	here.Restarter(func(string) error {
		_, err := u.RestartServer(u.ctx, ServerRestart{By: "update"})
		return err
	})
	u.group.Add(2)
	go func() {
		defer u.group.Done()
		u.recover(u.ctx)
		u.notice(u.ctx)
		u.complete(u.ctx)
		u.ownDefinition(u.ctx)
		u.looking(u.ctx)
	}()
	go func() {
		defer u.group.Done()
		u.relay(u.ctx, here)
	}()
}

// Close stops background update tasks and waits for completion.
func (u *Updater) Close() error {
	u.cancel()
	u.group.Wait()
	return nil
}

// presence returns the registered process presence, or nil before Attend.
func (u *Updater) presence() *install.Presence {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.here
}

// records returns the update records directory inside the settings directory.
func (u *Updater) records() string {
	return filepath.Join(u.config.Dir(), "updates")
}

// shared returns the cache directory shared across all processes of installation id.
func shared(id string) string {
	return filepath.Join(install.Cache(), "installs", id)
}

// Shared returns the shared cache directory for this installation.
func Shared() string {
	return shared(install.ID())
}

// looking runs periodic update checks and post-update tasks until ctx is canceled.
func (u *Updater) looking(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	changed := make(chan struct{}, 1)
	stop := u.config.Follow(func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	defer stop()
	for {
		u.lookIfDue(ctx)
		var timer *time.Timer
		var due <-chan time.Time
		if next := u.due(ctx); !next.IsZero() {
			timer = time.NewTimer(time.Until(next))
			due = timer.C
		}
		select {
		case <-ctx.Done():
		case <-due:
		case <-changed:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return
		}
		u.complete(ctx)
	}
}

// due returns when the next check or post-update retry is scheduled.
func (u *Updater) due(ctx context.Context) time.Time {
	now := time.Now()
	var next time.Time
	soon := func(at time.Time) {
		if !at.After(now) {
			at = now.Add(tick)
		}
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	if u.config.GetBool(updatesconfig.Check) {
		at := now
		if o, ok := u.Offered(); ok {
			wait := u.config.GetDuration(updatesconfig.CheckEvery)
			if o.Failure != "" {
				wait = min(wait, failedLookWait)
			}
			at = o.Checked.Add(wait)
		}
		soon(at)
	}
	// Only the updated binary runs its pending post-update tasks.
	if o, ok := u.owing(install.ID()); ok && o.Tries < triesMost {
		if serves(ctx, install.Running(), o.To, func() string { return install.Source(ctx) }) {
			at := now
			if o.Tries >= triesAtOnce {
				at = o.Last.Add(retryWait)
			}
			soon(at)
		}
	}
	return next
}

// relay forwards notices from other installation processes to event subscribers.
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

// emit sends an event to all subscribers, dropping messages for slow readers.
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

// Follow returns a channel of update events until ctx is canceled.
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

// Stands returns what stands for a stream of update events as it opens, its first event. For a stream of this process's own notices
// (mine) it is the notice the update another process runs stands by, and for any other stream the newer version the last check found,
// as an Offered event. When nothing stands it is a None event, which for a stream that is not mine says what the last check found, so a
// client learns the state by opening a stream, also when it opens one again after a break or on another server.
func (u *Updater) Stands(mine bool) Event {
	if mine {
		if told, ok := u.Told(); ok {
			return told
		}
		return Event{Kind: None}
	}
	o, _ := u.Offered()
	if o.Newer() {
		return Event{Kind: Offered, Text: o.Said(), Version: o.Version, At: o.Checked}
	}
	return Event{Kind: None, Text: o.Said(), At: o.Checked}
}

// Told returns the latest active notice from another process update as an event.
func (u *Updater) Told() (Event, bool) {
	here := u.presence()
	if here == nil {
		return Event{}, false
	}
	told, _ := here.Heard()
	if told.Words == "" || told.Done {
		return Event{}, false
	}
	return Event{Kind: Heard, Text: told.Words, Until: told.Until}, true
}
