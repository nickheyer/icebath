package install

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Purpose identifies the role of a running icebath process.
type Purpose string

const (
	// Server is the icebath program serving a settings folder.
	Server Purpose = "server"
	// Embedded is a program that runs an icebath server in its own process. An update tells it and never stops or restarts it, and its
	// service manager, if any, runs that program and not icebath.
	Embedded Purpose = "embedded"
)

// Process represents a registered icebath process for the current user.
type Process struct {
	PID int `json:"pid"`
	// OS process start timestamp used to guard against PID reuse.
	Start   int64   `json:"start,omitempty"`
	Purpose Purpose `json:"purpose"`
	// Install ID and resolved binary path.
	Install string `json:"install"`
	Program string `json:"program"`
	Build   Build  `json:"build"`
	// Active settings directory and profile name.
	Settings   string     `json:"settings"`
	Profile    string     `json:"profile"`
	Supervisor Supervisor `json:"supervisor"`
	Since      time.Time  `json:"since"`
	// Dedicated is set for an Embedded process whose program runs a dedicated server: it keeps the settings folder as the icebath
	// program does, serving the folder's control channel and listener itself, takes the folder over from a program that publishes it and
	// never hands it over.
	Dedicated bool `json:"dedicated,omitempty"`
	// Registry record and lock file base name.
	key string
}

// Announce configures process registration in the shared registry.
type Announce struct {
	// Registry key (generated if empty).
	Key      string
	Purpose  Purpose
	Settings string
	Profile  string
	// Supervisor overrides Supervised when Kind is set. An Embedded process with none is supervised by nothing: the service manager that
	// may run its program is that program's, so no update restarts it through it.
	Supervisor Supervisor
	// Optional callback returning the OS start timestamp for pid.
	Started func(pid int) (int64, bool)
	// Dedicated marks an Embedded process whose program runs a dedicated server (Process.Dedicated). It means nothing for any other
	// purpose.
	Dedicated bool
}

// askPoll is the polling interval when an active request is open or filesystem watches are untrusted.
const askPoll = time.Second

// Cache returns the user-wide icebath cache directory shared across settings folders.
func Cache() string {
	if dir, err := os.UserCacheDir(); err == nil {
		return filepath.Join(dir, "icebath")
	}
	return filepath.Join(os.TempDir(), "icebath-"+strconv.Itoa(os.Getuid()))
}

// folder returns the directory storing process registry entries.
func folder() string {
	return filepath.Join(Cache(), "processes")
}

// recordPath returns the JSON record path for key.
func recordPath(key string) string {
	return filepath.Join(folder(), key+".json")
}

func lockPath(key string) string {
	return filepath.Join(folder(), key+".lock")
}

// Live reports whether this process still owns its registry file lock.
func (p Process) Live() bool {
	return held(p.key)
}

// Keeps reports whether the process keeps its settings folder as an icebath server does: the icebath program, or a program that runs a
// dedicated embedded server. Such a process holds the folder from its start, takes it over from a program that publishes it and never
// hands it over.
func (p Process) Keeps() bool {
	return p.Purpose == Server || p.Purpose == Embedded && p.Dedicated
}

// held reports whether another process owns the lock for key.
func held(key string) bool {
	release, free, err := fsx.TryLock(lockPath(key))
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	if free {
		release()
		return false
	}
	return true
}

// Processes returns all live registered icebath processes sorted by start time, pruning stale entries.
func Processes() []Process {
	entries, err := os.ReadDir(folder())
	if err != nil {
		return nil
	}
	var out []Process
	for _, entry := range entries {
		key, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || entry.IsDir() {
			continue
		}
		if !held(key) {
			os.Remove(recordPath(key))
			os.Remove(lockPath(key))
			continue
		}
		data, err := os.ReadFile(recordPath(key))
		if err != nil {
			continue
		}
		var p Process
		if json.Unmarshal(data, &p) != nil {
			continue
		}
		p.key = key
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b Process) int { return a.Since.Compare(b.Since) })
	return out
}

// OfInstall filters processes to those matching install ID.
func OfInstall(processes []Process, id string) []Process {
	return slices.DeleteFunc(slices.Clone(processes), func(p Process) bool { return p.Install != id })
}

// OfSettings filters processes to those using settings directory dir.
func OfSettings(processes []Process, dir string) []Process {
	want := folded(dir)
	return slices.DeleteFunc(slices.Clone(processes), func(p Process) bool { return folded(p.Settings) != want })
}

// folded normalizes dir by resolving symlinks and lowercasing on case-insensitive filesystems.
func folded(dir string) string {
	dir = fsx.Resolved(filepath.Clean(dir))
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(dir)
	}
	return dir
}

// Presence manages this process's registry entry and handles incoming coordination requests.
type Presence struct {
	self Process
	busy func() string
	end  func()
	mu   sync.Mutex
	// Releases the registry lock, or nil if not registered.
	release func()
	// Latest coordination notice and broadcast channel closed on updates.
	told   Told
	change chan struct{}
	// Last acknowledgment sent per active request ID.
	answered map[string]Ack
	// Exit reason set when a coordination request ends this process.
	ended string
	// restarts marks the coming stop of this process as a planned restart, and restarted holds the requests it was called for.
	restarts  func()
	restarted map[string]bool
	// restarter restarts this process through its own service manager once its active work finishes, or nil when it cannot.
	restarter func(why string) error
	// idle holds why this process ends at its first idle moment, or empty when no such end is pending. idled wakes the watcher when
	// one is set.
	idle  string
	idled chan struct{}
	stop  chan struct{}
	done  chan struct{}
}

// Present registers this process and starts watching for coordination requests. Always returns a non-nil Presence.
// If registration fails, it also returns an error describing why the process is unreachable.
func Present(announce Announce, busy func() string, end func()) (*Presence, error) {
	p := &Presence{busy: busy, end: end, change: make(chan struct{}), answered: map[string]Ack{}, idled: make(chan struct{}, 1),
		stop: make(chan struct{}), done: make(chan struct{})}
	sup := announce.Supervisor
	if sup.Kind == "" && announce.Purpose != Embedded {
		sup = Supervised()
	}
	p.self = Process{PID: os.Getpid(), Purpose: announce.Purpose, Install: ID(), Program: program(), Build: Running(),
		Settings: announce.Settings, Profile: announce.Profile, Supervisor: sup, Since: time.Now(),
		Dedicated: announce.Purpose == Embedded && announce.Dedicated}
	if announce.Started != nil {
		p.self.Start, _ = announce.Started(p.self.PID)
	}
	p.self.key = announce.Key
	if p.self.key == "" {
		var suffix [4]byte
		rand.Read(suffix[:])
		p.self.key = strconv.Itoa(p.self.PID) + "-" + hex.EncodeToString(suffix[:])
	}
	release, free, err := fsx.TryLock(lockPath(p.self.key))
	if err == nil && !free {
		err = errors.New("lock is owned by another process")
	}
	if err == nil {
		p.release = release
		err = p.save()
	}
	if err != nil {
		if p.release != nil {
			p.release()
			p.release = nil
		}
		close(p.done)
		return p, fmt.Errorf("Failed to register in process registry at %s, so updates and uninstalls from other processes cannot "+
			"reach this instance: %v.", folder(), err)
	}
	go p.watch()
	return p, nil
}

// save publishes the current process record without waiting for the disk. Processes reads an entry only while its lock is held by the
// live process it names, and a crash or a reboot frees that lock, so an entry left behind is removed unread and never needs to be
// durable.
func (p *Presence) save() error {
	data, err := json.Marshal(p.self)
	if err != nil {
		return err
	}
	return fsx.Publish(recordPath(p.self.key), data, 0o600)
}

// SetProfile updates the active profile in this process's registry record, writing only when it changes.
func (p *Presence) SetProfile(profile string) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.release == nil || p.self.Profile == profile {
		return nil
	}
	was := p.self.Profile
	p.self.Profile = profile
	if err := p.save(); err != nil {
		// The record on disk still has the old profile, so the next call writes again.
		p.self.Profile = was
		return err
	}
	return nil
}

// Self returns a snapshot of this process's registry record.
func (p *Presence) Self() Process {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.self
}

// Heard returns the latest coordination notice and a channel that closes when a new notice arrives.
func (p *Presence) Heard() (Told, <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.told, p.change
}

// Restarts sets the function that marks the coming stop of this process as a planned restart. It is called once for each request that
// stops this process in order to start it again, before the stop begins, so chats with work under way hear that the server restarts.
func (p *Presence) Restarts(mark func()) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.restarts = mark
}

// Restarter sets what restarts this process through its own service manager once its active work finishes, serving until then, which
// a request that wants Restart has it do. why is what the request said. It returns an error when this process cannot restart itself.
func (p *Presence) Restarter(restart func(why string) error) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.restarter = restart
}

// restartsItself has this process restart through its own service manager once its active work finishes, and reports whether it took
// the restart.
func (p *Presence) restartsItself(why string) bool {
	p.mu.Lock()
	restart := p.restarter
	p.mu.Unlock()
	return restart != nil && restart(why) == nil
}

// restart marks the stop the request id brings as a planned restart, once.
func (p *Presence) restart(id string) {
	p.mu.Lock()
	mark, done := p.restarts, p.restarted[id]
	if p.restarted == nil {
		p.restarted = map[string]bool{}
	}
	p.restarted[id] = true
	p.mu.Unlock()
	if mark != nil && !done {
		mark()
	}
}

// End triggers process shutdown and prints why on Close.
func (p *Presence) End(why string) {
	p.mu.Lock()
	first := p.ended == ""
	p.ended = why
	p.mu.Unlock()
	if first && p.end != nil {
		p.end()
	}
}

// EndIdle ends this process at its first idle moment, at once when it is idle now, and prints why on Close.
func (p *Presence) EndIdle(why string) {
	if p == nil {
		return
	}
	if !p.working() {
		p.End(why)
		return
	}
	p.pend(why)
}

// Doing says what active work holds this process, empty when it is idle or nothing reports its work.
func (p *Presence) Doing() string {
	if p == nil || p.busy == nil {
		return ""
	}
	return p.busy()
}

// working reports whether this process has active work under way.
func (p *Presence) working() bool {
	return p.busy != nil && p.busy() != ""
}

// pend keeps an end for the first idle moment and wakes the watcher, which looks for that moment.
func (p *Presence) pend(why string) {
	p.mu.Lock()
	p.idle = why
	p.mu.Unlock()
	select {
	case p.idled <- struct{}{}:
	default:
	}
}

// pending reports whether an end waits for the first idle moment.
func (p *Presence) pending() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.idle != ""
}

// settle takes a pending end once this process is idle: the requests it heard Go for while busy get the Ending acknowledgment, when
// they still exist, and the process ends.
func (p *Presence) settle() {
	p.mu.Lock()
	why := p.idle
	p.mu.Unlock()
	if why == "" || p.working() {
		return
	}
	p.mu.Lock()
	p.idle = ""
	p.mu.Unlock()
	for id, ack := range p.answered {
		if ack.State != Draining {
			continue
		}
		if _, ok := readAsk(id); ok {
			ack.State, ack.At = Ending, time.Now()
			if data, err := json.Marshal(ack); err == nil {
				fsx.Publish(filepath.Join(answersDir(id), p.self.key+".json"), data, 0o600)
			}
		}
		p.answered[id] = ack
	}
	p.End(why)
}

// Close unregisters this process and prints any request-driven exit reason to stderr, except in a program that runs an icebath server
// in its own process, which reads it from Ended.
func (p *Presence) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	release, ended, embedded := p.release, p.ended, p.self.Purpose == Embedded
	p.release = nil
	p.mu.Unlock()
	if release == nil {
		return nil
	}
	close(p.stop)
	<-p.done
	os.Remove(recordPath(p.self.key))
	release()
	os.Remove(lockPath(p.self.key))
	if ended != "" && !embedded {
		fmt.Fprintln(os.Stderr, ended)
	}
	return nil
}

// Ended returns why a coordination request ended this process, empty while none did.
func (p *Presence) Ended() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ended
}

// tell publishes a new coordination notice to listeners.
func (p *Presence) tell(told Told) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.told = told
	close(p.change)
	p.change = make(chan struct{})
}

// watch handles incoming coordination requests until Close using filesystem notifications
// (falling back to polling when active requests exist or watches are untrusted).
func (p *Presence) watch() {
	defer close(p.done)
	watch := fsx.NewWatch(asksDir())
	defer watch.Close()
	seen, trusted, told := "", true, false
	for {
		if stamp, settled := fsx.Settled(asksDir()); told || stamp != seen || !trusted || len(p.answered) > 0 {
			seen, trusted = stamp, settled
			p.answer()
		}
		// Whether this process is busy has no change feed, so a pending end looks for the first idle moment on the timer.
		waiting := p.pending()
		if waiting {
			p.settle()
		}
		var timer *time.Timer
		var tick <-chan time.Time
		if len(p.answered) > 0 || waiting || !watch.Trusted() {
			timer = time.NewTimer(askPoll)
			tick = timer.C
		}
		told = false
		stopped := false
		select {
		case <-p.stop:
			stopped = true
		case <-watch.Changed():
			told = true
		case <-p.idled:
		case <-tick:
		}
		if timer != nil {
			timer.Stop()
		}
		if stopped {
			return
		}
	}
}
