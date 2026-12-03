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

// followPoll is how often the acts journal is read while an act is pending or owed, and whenever the journal's watch is not trusted.
const followPoll = time.Second

// Id a window names itself with: hex digits
var windowShape = regexp.MustCompile(`^[0-9a-f]{1,64}$`)

// What became of the profile a window is on: it was renamed to a name, or it was deleted, which moves the window to the default profile
type Change struct {
	Renamed string
	Deleted bool
}

// A window on a profile through this server, kept in this process's record and told when its profile is renamed or deleted
type Attendance struct {
	p      *Profiles
	window string
	mu     sync.Mutex
	on     string
	told   []Change
	closed bool
	// Signals a change without blocking the sender
	ready chan struct{}
}

// Windows on profiles through this server, and the profiles this process works on
type windows struct {
	mu   sync.Mutex
	here []*Attendance
	// Profiles in use whose User hooks already ran
	using map[string]bool
	// Profiles of the sessions this process runs, from the last check
	sessions []string
	// Called with the windows here each time they change; nil for none
	recorded func(windows []running.Window)
	// Ends the watch, nil before it starts; and whether the profiles were closed, after which no watch starts and no window attends
	stop   context.CancelFunc
	done   chan struct{}
	closed bool
	// Tells the watch that this process took a session to run or let one go, without blocking the sender
	worked chan struct{}
	// Held by one refresh at a time from finding the profiles of the sessions to keeping what it found, so of two at once the one that
	// found last keeps last
	refreshing sync.Mutex
	// Other installs already reported on a profile, by install and profile
	told map[string]bool
	// Stamp of the records of the processes and the profiles in use here as the last look for other installs found them, and whether the
	// folder was settled then (fsx.Settled): a look at one that changed too lately to tell is taken again
	looked  string
	trusted bool
	inUse   []string
}

// Puts the window on the profile until the attendance closes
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
		return nil, errors.New("This icebath is stopping, so no terminal can be put on a profile through it now.")
	}
	p.windows.here = append(p.windows.here, a)
	p.windows.mu.Unlock()
	p.writeWindows()
	p.refresh()
	p.watch()
	return a, nil
}

// Profile the window is on now
func (a *Attendance) Profile() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.on
}

// Signals each change of the window's profile; Changes returns them
func (a *Attendance) Ready() <-chan struct{} {
	return a.ready
}

// Changes of the window's profile since the last call, oldest first
func (a *Attendance) Changes() []Change {
	a.mu.Lock()
	defer a.mu.Unlock()
	told := a.told
	a.told = nil
	return told
}

// Moves the window to the profile and reports the change, if any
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

// Ends the attendance; closing again does nothing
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

// Writes the windows here and their profiles into this process's record, which every process of the settings folder reads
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
		log.Warn().Err(err).Msg("The windows of this process could not be written into its record")
	}
	p.windows.mu.Lock()
	recorded := p.windows.recorded
	p.windows.mu.Unlock()
	if recorded != nil {
		recorded(list)
	}
}

// Calls fn with the windows here each time they change
func (p *Profiles) OnRecord(fn func(windows []running.Window)) {
	p.windows.mu.Lock()
	defer p.windows.mu.Unlock()
	p.windows.recorded = fn
}

// Count of windows on each profile across all processes, leaving out the window named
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

// Windows here on the profile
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

// Moves the windows here to the renamed profile and tells each one, except the window that asked for the rename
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

// Moves the windows here from a deleted profile to the default profile and tells each one
func (p *Profiles) gone(name string) {
	for _, a := range p.attending(name) {
		a.tell(Change{Deleted: true}, Default)
	}
	p.writeWindows()
	p.refresh()
}

// Profiles this process works on: the one it started on, its windows' profiles and its sessions' profiles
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

// Whether this process works on the profile
func (p *Profiles) Using(name string) bool {
	return slices.Contains(p.InUse(), name)
}

// Sets how to find the profiles of the sessions this process runs, which are found again each time Worked says they changed
func (p *Profiles) Working(working func() []string) {
	p.windows.mu.Lock()
	defer p.windows.mu.Unlock()
	p.working = working
}

// Tells that this process took a session to run or let one go, so the watch finds the profiles of its sessions again; returns at once
func (p *Profiles) Worked() {
	select {
	case p.windows.worked <- struct{}{}:
	default:
	}
}

// Runs the User hooks of each profile that came into use since the last check; a profile that left use runs them again when it comes back.
// One refresh at a time finds and keeps the profiles, so one that found them before a change never keeps them after one that found them
// since; the hooks run outside, as they may refresh in turn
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
		// A process that owns a session looks at its lock file for as long, so a lock file deleted by hand never reads as its end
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
			log.Warn().Str("profile", name).Err(err).Msg("What the features keep of a profile in use could not all be taken up")
		}
	}
}

// Starts the watch, if it is not running yet and the profiles were not closed: a look at the journal of acts and one at the folder of the
// records of the processes as the system tells that either changed (fsx.Watch), each read further only once it changed, and once a second
// while an act another process left under way is tested for whether that process still runs; the profiles of the sessions here are found
// again each time Worked says they changed. A session of
// this process that another one took over, as it found this one ended, is let go here as this process next touches it and is refused,
// which says so through Worked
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
			// A timer runs while another process's act is pending, while this process owes an act to the journal, and whenever the watch
			// is not trusted (a share, or a watch that has not passed its proof), so an act is still followed within followPoll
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

// followDue reports whether the journal is looked at again on a timer: an act of another process is under way, whose end no file may
// tell, or an act of this one is owed to the journal.
func (p *Profiles) followDue() bool {
	p.journal.mu.Lock()
	defer p.journal.mu.Unlock()
	return p.journal.blocker != "" || len(p.journal.owed) > 0
}

// Warns once per profile in use when another install of icebath also runs on it. The records are read again only once their folder
// changed or the profiles in use here did: an install that comes, or a process that puts a window on another profile, writes its record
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
	// The folder of the records changed: a lock file or record of this process deleted by hand is put back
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
			teller(name, "Another install of icebath ("+programOf(other)+") is also running on "+name+". Close one of them before "+
				"you change settings, or they may undo each other's changes.")
		}
	}
}

// Program path of a process, or its install id when the path is unknown
func programOf(p running.Process) string {
	if p.Program != "" {
		return p.Program
	}
	return p.Install
}

// Stops the check and ends the attendance of every window still here; no watch starts and no window attends after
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
	// A process running as root gives what it wrote meanwhile to the owner its settings folder names, as it did when it started
	if h := Settled(p.config); h.Owned() && os.Geteuid() == 0 {
		if _, problems := Settle(p.config); len(problems) > 0 {
			return errors.New(strings.Join(problems, " "))
		}
	}
	return nil
}
