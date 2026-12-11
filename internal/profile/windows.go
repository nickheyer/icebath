package profile

import (
	"context"
	"errors"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// followPoll is how often the acts journal is polled while an operation is pending or owed, or when the watcher is untrusted.
const followPoll = time.Second

// windowShape matches valid hexadecimal window IDs.
var windowShape = regexp.MustCompile(`^[0-9a-f]{1,64}$`)

// Change describes a profile rename or deletion affecting an active window.
type Change struct {
	Renamed string
	Deleted bool
}

// Attendance tracks an open terminal window attached to a profile and receives notifications on rename or deletion.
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

// windows tracks local window attendances, active session profiles, and peer-install warnings.
type windows struct {
	mu   sync.Mutex
	here []*Attendance
	// Profiles with User.Use hooks already run in this process.
	using map[string]bool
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
	// Peer install+profile pairs already warned about.
	told map[string]bool
	// Last observed process-directory stamp, settled state, and in-use profile list.
	looked  string
	trusted bool
	inUse   []string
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
	if !windowShape.MatchString(window) {
		window = strs.Random(16)
	}
	a := &Attendance{p: p, window: window, on: canon, ready: make(chan struct{}, 1)}
	p.windows.mu.Lock()
	if p.windows.closed {
		p.windows.mu.Unlock()
		return nil, errors.New("icebath is shutting down, so new terminals cannot attach to a profile.")
	}
	p.windows.here = append(p.windows.here, a)
	p.windows.mu.Unlock()
	p.writeWindows()
	p.refresh()
	p.watch()
	return a, nil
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

// writeWindows publishes this process's attached windows to its shared running-process record.
func (p *Profiles) writeWindows() {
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

// refresh updates active profiles and invokes User.Use hooks for newly active profiles.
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
		if err := p.Registry.Use(name); err != nil {
			log.Warn().Str("profile", name).Err(err).Msg("Failed to initialize feature state for active profile")
		}
	}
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
		p.strangers()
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
				p.strangers()
			case <-watch.Changed():
				p.follow()
				p.strangers()
			case <-tick:
				p.follow()
				p.strangers()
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

// strangers warns once per active profile if another icebath installation is concurrently running on it.
func (p *Profiles) strangers() {
	self := p.Self()
	if self == nil {
		return
	}
	mine := self.Process().Install
	using := p.InUse()
	stamp, settled := running.Settled(p.config.Dir())
	p.windows.mu.Lock()
	same := stamp == p.windows.looked && p.windows.trusted && slices.Equal(using, p.windows.inUse)
	p.windows.looked, p.windows.trusted, p.windows.inUse = stamp, settled, using
	p.windows.mu.Unlock()
	if same {
		return
	}
	// Restore our lock or process record if manually removed while running.
	self.Mend()
	for _, other := range running.List(p.config.Dir()) {
		if other.Install == mine || other.Install == "" {
			continue
		}
		for _, name := range other.Profiles() {
			if !slices.Contains(using, name) {
				continue
			}
			key := other.Install + "\x00" + name
			p.windows.mu.Lock()
			told := p.windows.told[key]
			if !told {
				if p.windows.told == nil {
					p.windows.told = map[string]bool{}
				}
				p.windows.told[key] = true
			}
			teller := p.teller
			p.windows.mu.Unlock()
			if told || teller == nil {
				continue
			}
			teller(name, "Another icebath installation ("+programOf(other)+") is also running on "+name+". Close one before "+
				"changing settings so they do not overwrite each other.")
		}
	}
}

// programOf returns the executable path of p, falling back to its install ID.
func programOf(p running.Process) string {
	if p.Program != "" {
		return p.Program
	}
	return p.Install
}

// Close stops the watcher, detaches all open windows, records a clean container stop, and finalizes directory ownership if running as
// root.
func (p *Profiles) Close() error {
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
