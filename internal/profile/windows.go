package profile

import (
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// followPoll is how often the acts journal is polled while an operation is pending or owed, or when the watcher is untrusted.
const followPoll = time.Second

// windowShape matches valid hexadecimal window IDs.
var windowShape = lazyRegexp(`^[0-9a-f]{1,64}$`)

// Change describes a profile rename or deletion affecting an active window.
type Change struct {
	Renamed string
	Deleted bool
}

// Attendance tracks a window that holds a profile and receives notifications on its rename or deletion.
type Attendance struct {
	p      *Profiles
	window string
	mu     sync.Mutex
	on     string
	told   []Change
	closed bool
	// Buffered channel signaling pending changes without blocking senders.
	ready chan struct{}
}

// windows tracks local window attendances and active session profiles.
type windows struct {
	mu   sync.Mutex
	here []*Attendance
	// Profiles with User.Use hooks already run in this process.
	using map[string]bool
	// Set from Load until Activate: the User hooks wait, and Activate runs them for every profile in use at that moment
	waiting bool
	// Context for the User hooks: derived from the process context by Activate, Background before Activate
	hooks context.Context
	// Profiles with active sessions in this process from the latest refresh.
	sessions []string
	// Callback invoked whenever the local window list updates (nil if unset).
	recorded func(windows []running.Window)
	// Watcher shutdown controls and closed state.
	stop   context.CancelFunc
	done   chan struct{}
	closed bool
	// Buffered channel notifying the watcher when local session profiles change.
	worked chan struct{}
	// Serializes session profile refresh checks so stale reads cannot overwrite newer ones.
	refreshing sync.Mutex
}

// Attend registers a window on profile name until Close is called.
func (p *Profiles) Attend(window, name string) (*Attendance, error) {
	canon, err := Canon(name)
	if err != nil {
		return nil, err
	}
	if !p.Exists(canon) {
		return nil, missing(canon)
	}
	if !windowShape().MatchString(window) {
		window = strs.Random(16)
	}
	a := &Attendance{p: p, window: window, on: canon, ready: make(chan struct{}, 1)}
	p.windows.mu.Lock()
	if p.windows.closed {
		p.windows.mu.Unlock()
		return nil, errors.New("The icebath server is stopping, so no window can hold a profile now. Connect again once it restarts.")
	}
	p.windows.here = append(p.windows.here, a)
	p.windows.mu.Unlock()
	p.writeWindows()
	p.refresh()
	p.watch()
	return a, nil
}

// RenamedTo returns the profile that carries old among its previous names, for a window that held old and comes back after a rename it
// did not hear, or "" when old names a profile that exists or none carries it. When more than one profile carried old, the one renamed
// from it last wins: old is the newest of its previous names.
func (p *Profiles) RenamedTo(old string) string {
	canon, err := Normalize(old)
	if err != nil || p.Exists(canon) {
		return ""
	}
	names, err := p.List()
	if err != nil {
		return ""
	}
	found := ""
	for _, name := range names {
		history := ReadMeta(p.Dir(name)).PreviousNames
		switch {
		case len(history) > 0 && history[len(history)-1] == canon:
			return name
		case found == "" && slices.Contains(history, canon):
			found = name
		}
	}
	return found
}

// Profile returns the active profile attached to this window.
func (a *Attendance) Profile() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.on
}

// Ready returns a channel signaled when profile changes are queued for this window.
func (a *Attendance) Ready() <-chan struct{} {
	return a.ready
}

// Changes returns and clears queued profile changes for this window in chronological order.
func (a *Attendance) Changes() []Change {
	a.mu.Lock()
	defer a.mu.Unlock()
	told := a.told
	a.told = nil
	return told
}

// tell updates the attached profile and queues change for the window if non-empty.
func (a *Attendance) tell(change Change, to string) {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.on = to
	if change != (Change{}) {
		a.told = append(a.told, change)
	}
	a.mu.Unlock()
	if change == (Change{}) {
		return
	}
	select {
	case a.ready <- struct{}{}:
	default:
	}
}

// Close detaches this window from its profile (subsequent calls are no-ops).
func (a *Attendance) Close() {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.closed = true
	a.mu.Unlock()
	a.p.windows.mu.Lock()
	a.p.windows.here = slices.DeleteFunc(a.p.windows.here, func(b *Attendance) bool { return b == a })
	a.p.windows.mu.Unlock()
	a.p.writeWindows()
	a.p.refresh()
}

// writeWindows publishes this process's attached windows to its shared running-process record, applying each of more in the same
// write, so a caller that changes other record fields together with the windows writes it once.
func (p *Profiles) writeWindows(more ...func(record *running.Process)) {
	self := p.Self()
	if self == nil {
		return
	}
	p.windows.mu.Lock()
	var list []running.Window
	for _, a := range p.windows.here {
		list = append(list, running.Window{ID: a.window, Profile: a.Profile()})
	}
	p.windows.mu.Unlock()
	err := self.Update(func(record *running.Process) {
		record.Windows = list
		for _, change := range more {
			change(record)
		}
	})
	if err != nil {
		log.Warn().Err(err).Msg("Failed to write window list to process record")
	}
	p.windows.mu.Lock()
	recorded := p.windows.recorded
	p.windows.mu.Unlock()
	if recorded != nil {
		recorded(list)
	}
}

// OnRecord registers fn to be invoked whenever this process's window list updates.
func (p *Profiles) OnRecord(fn func(windows []running.Window)) {
	p.windows.mu.Lock()
	defer p.windows.mu.Unlock()
	p.windows.recorded = fn
}

// Windows counts open windows per profile across all live processes, excluding window ID except.
func (p *Profiles) Windows(except string) map[string]int {
	counts := map[string]int{}
	for _, process := range running.List(p.config.Dir()) {
		on := map[string]string{}
		for _, w := range process.Windows {
			on[w.ID] = w.Profile
		}
		for window, profile := range on {
			if window != except {
				counts[profile]++
			}
		}
	}
	return counts
}

// attending returns local window attendances currently on profile name.
func (p *Profiles) attending(name string) []*Attendance {
	p.windows.mu.Lock()
	defer p.windows.mu.Unlock()
	var out []*Attendance
	for _, a := range p.windows.here {
		if a.Profile() == name {
			out = append(out, a)
		}
	}
	return out
}

// moved updates local windows from old to renamed and notifies all windows except asker.
func (p *Profiles) moved(old, renamed, asker string) {
	for _, a := range p.attending(old) {
		change := Change{Renamed: renamed}
		if a.window == asker {
			change = Change{}
		}
		a.tell(change, renamed)
	}
	p.writeWindows()
	p.refresh()
}

// gone moves local windows on a deleted profile to the default profile and notifies them.
func (p *Profiles) gone(name string) {
	for _, a := range p.attending(name) {
		a.tell(Change{Deleted: true}, Default)
	}
	p.writeWindows()
	p.refresh()
}

// InUse returns the sorted list of profiles used by this process (startup, windows, or active sessions).
func (p *Profiles) InUse() []string {
	set := map[string]bool{}
	if start := p.config.Profile(); start != "" {
		set[start] = true
	}
	p.windows.mu.Lock()
	for _, a := range p.windows.here {
		set[a.Profile()] = true
	}
	for _, name := range p.windows.sessions {
		set[name] = true
	}
	p.windows.mu.Unlock()
	return slices.Sorted(maps.Keys(set))
}

// Using reports whether profile name is currently in use by this process.
func (p *Profiles) Using(name string) bool {
	return slices.Contains(p.InUse(), name)
}

// Working registers the callback used to discover profiles with active sessions in this process.
func (p *Profiles) Working(working func() []string) {
	p.windows.mu.Lock()
	defer p.windows.mu.Unlock()
	p.working = working
}

// Worked signals the watcher to refresh active session profiles without blocking.
func (p *Profiles) Worked() {
	select {
	case p.windows.worked <- struct{}{}:
	default:
	}
}

// refresh updates active profiles and invokes User.Use hooks for newly active profiles. While the hooks wait for Activate it leaves the
// hooked profiles unrecorded, so Activate runs User hooks for every profile in use at that moment.
func (p *Profiles) refresh() {
	p.windows.refreshing.Lock()
	p.windows.mu.Lock()
	working := p.working
	p.windows.mu.Unlock()
	if working != nil {
		sessions := working()
		p.windows.mu.Lock()
		p.windows.sessions = sessions
		p.windows.mu.Unlock()
		// Keep our lock file active while owning sessions so manual lock deletion does not appear as process exit.
		p.Self().Keep("sessions", len(sessions) > 0)
	}
	now := p.InUse()
	p.windows.mu.Lock()
	if p.windows.waiting {
		p.windows.mu.Unlock()
		p.windows.refreshing.Unlock()
		return
	}
	ctx := p.windows.hooks
	var fresh []string
	for _, name := range now {
		if !p.windows.using[name] {
			fresh = append(fresh, name)
		}
	}
	p.windows.using = map[string]bool{}
	for _, name := range now {
		p.windows.using[name] = true
	}
	p.windows.mu.Unlock()
	p.windows.refreshing.Unlock()
	for _, name := range fresh {
		if !p.Exists(name) {
			continue
		}
		if err := p.Registry.Use(ctx, name); err != nil {
			log.Warn().Str("profile", name).Err(err).Msg("Failed to initialize feature state for active profile")
		}
	}
}

// hooked returns the context the User hooks run under, and false while they wait for Activate.
func (p *Profiles) hooked() (context.Context, bool) {
	p.windows.mu.Lock()
	defer p.windows.mu.Unlock()
	return p.windows.hooks, !p.windows.waiting
}

// watch starts the background watcher for journal updates, process directory changes, and session activity.
func (p *Profiles) watch() {
	p.windows.mu.Lock()
	defer p.windows.mu.Unlock()
	if p.windows.stop != nil || p.windows.closed {
		return
	}
	ctx, stop := context.WithCancel(context.Background())
	p.windows.stop, p.windows.done = stop, make(chan struct{})
	worked, done := p.windows.worked, p.windows.done
	go func() {
		defer close(done)
		watch := fsx.NewWatch(p.journalPath(), running.Folder(p.config.Dir()))
		defer watch.Close()
		p.follow()
		for {
			// Poll periodically while a peer operation is pending, an outcome is queued, or the filesystem watch is untrusted.
			var timer *time.Timer
			var tick <-chan time.Time
			if p.followDue() || !watch.Trusted() {
				timer = time.NewTimer(followPoll)
				tick = timer.C
			}
			select {
			case <-ctx.Done():
			case <-worked:
				p.refresh()
			case <-watch.Changed():
				p.follow()
			case <-tick:
				p.follow()
			}
			if timer != nil {
				timer.Stop()
			}
			if ctx.Err() != nil {
				return
			}
		}
	}()
}

// followDue reports whether the journal needs periodic polling due to a pending peer operation or queued local outcome.
func (p *Profiles) followDue() bool {
	p.journal.mu.Lock()
	defer p.journal.mu.Unlock()
	return p.journal.blocker != "" || len(p.journal.owed) > 0
}

// Close stops the watcher, detaches all open windows, records a clean container stop, and finalizes directory ownership if running as
// root. It works whether or not Activate ran: no Activate starts after it, and a running one ends its hooks' context and finishes first.
func (p *Profiles) Close() error {
	p.start.mu.Lock()
	p.start.done = true
	unhook := p.start.stop
	p.start.mu.Unlock()
	if unhook != nil {
		unhook()
	}
	p.start.running.Lock()
	defer p.start.running.Unlock()
	p.windows.mu.Lock()
	stop, done := p.windows.stop, p.windows.done
	p.windows.stop, p.windows.closed = nil, true
	attending := slices.Clone(p.windows.here)
	p.windows.mu.Unlock()
	if stop != nil {
		stop()
		<-done
	}
	for _, a := range attending {
		a.Close()
	}
	// The next container start reads this stop as clean.
	p.leftBoot()
	// Re-apply configured ownership when running as root so newly written files belong to the target user.
	if h := Settled(p.config); h.Owned() && os.Geteuid() == 0 {
		if _, problems := Settle(p.config, nil); len(problems) > 0 {
			return errors.New(strings.Join(problems, " "))
		}
	}
	return nil
}
