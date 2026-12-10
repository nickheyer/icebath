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

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Purpose identifies the role of a running icebath process.
type Purpose string

const (
	// Background icebath server.
	Server Purpose = "server"
	// Interactive app or CLI command.
	Window Purpose = "window"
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
	// Optional callback returning the OS start timestamp for pid.
	Started func(pid int) (int64, bool)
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
	stop  chan struct{}
	done  chan struct{}
}

// Present registers this process and starts watching for coordination requests. Always returns a non-nil Presence.
// If registration fails, it also returns an error describing why the process is unreachable.
func Present(announce Announce, busy func() string, end func()) (*Presence, error) {
	p := &Presence{busy: busy, end: end, change: make(chan struct{}), answered: map[string]Ack{}, stop: make(chan struct{}),
		done: make(chan struct{})}
	p.self = Process{PID: os.Getpid(), Purpose: announce.Purpose, Install: ID(), Program: program(), Build: Running(),
		Settings: announce.Settings, Profile: announce.Profile, Supervisor: Supervised(), Since: time.Now()}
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

// save writes the current process record to disk.
func (p *Presence) save() error {
	data, err := json.Marshal(p.self)
	if err != nil {
		return err
	}
	return fsx.Write(recordPath(p.self.key), data, 0o600)
}

// SetProfile updates the active profile in this process's registry record.
func (p *Presence) SetProfile(profile string) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.release == nil {
		return nil
	}
	p.self.Profile = profile
	return p.save()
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

// Close unregisters this process and prints any request-driven exit reason to stderr.
func (p *Presence) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	release, ended := p.release, p.ended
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
	if ended != "" {
		fmt.Fprintln(os.Stderr, ended)
	}
	return nil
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
		var timer *time.Timer
		var tick <-chan time.Time
		if len(p.answered) > 0 || !watch.Trusted() {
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
