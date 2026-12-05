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

// What an icebath process is
type Purpose string

const (
	// icebath server
	Server Purpose = "server"
	// The app, or a command run once
	Window Purpose = "window"
)

// One icebath process of this user as it announced itself
type Process struct {
	PID int `json:"pid"`
	// Start time as the system reads it, which tells this process from a later one given the same pid
	Start   int64   `json:"start,omitempty"`
	Purpose Purpose `json:"purpose"`
	// Install of its program, as ID names it, and the program, links followed
	Install string `json:"install"`
	Program string `json:"program"`
	Build   Build  `json:"build"`
	// Settings folder it uses and the profile it works on
	Settings   string     `json:"settings"`
	Profile    string     `json:"profile"`
	Supervisor Supervisor `json:"supervisor"`
	Since      time.Time  `json:"since"`
	// Name of its record, which names its lock too
	key string
}

// What a process announces of itself
type Announce struct {
	// Key of the record, the same as the key of the process's record in its settings folder. One is made when empty
	Key      string
	Purpose  Purpose
	Settings string
	Profile  string
	// Start time of a process as the system reads it, false when it can't be read
	Started func(pid int) (int64, bool)
}

// askPoll is the pause between looks at the asks while one is in hand, and where the system tells of no changes.
const askPoll = time.Second

// Folder of what every icebath of this user shares whatever settings folder each uses: the user's cache folder, otherwise one of the
// system's temporary folder of this user's own
func Cache() string {
	if dir, err := os.UserCacheDir(); err == nil {
		return filepath.Join(dir, "icebath")
	}
	return filepath.Join(os.TempDir(), "icebath-"+strconv.Itoa(os.Getuid()))
}

// Folder of the record of every icebath process of this user
func folder() string {
	return filepath.Join(Cache(), "processes")
}

// Path of a record or of its lock
func recordPath(key string) string {
	return filepath.Join(folder(), key+".json")
}

func lockPath(key string) string {
	return filepath.Join(folder(), key+".lock")
}

// Whether the process still holds the lock of its record
func (p Process) Live() bool {
	return held(p.key)
}

// Whether a process holds the lock of the record of the key. One free is let go again at once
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

// Every live icebath process of this user, this one included, in the order they started. The record of one that ended is removed as it
// is read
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

// The processes of the install
func OfInstall(processes []Process, id string) []Process {
	return slices.DeleteFunc(slices.Clone(processes), func(p Process) bool { return p.Install != id })
}

// The processes of the settings folder, compared with links followed and case folded where the system folds it
func OfSettings(processes []Process, dir string) []Process {
	want := folded(dir)
	return slices.DeleteFunc(slices.Clone(processes), func(p Process) bool { return folded(p.Settings) != want })
}

// Folder as two names of it compare: links followed, and case folded on the systems whose file names ignore it
func folded(dir string) string {
	dir = fsx.Resolved(filepath.Clean(dir))
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(dir)
	}
	return dir
}

// This process in the record of the icebath processes, and the asks it answers
type Presence struct {
	self Process
	busy func() string
	end  func()
	mu   sync.Mutex
	// Releases the lock of the record, nil when none is held
	release func()
	// Latest of what asks of others told this process, and the channel closed when the next comes
	told   Told
	change chan struct{}
	// What each ask in hand told this process last, by its id
	answered map[string]Ack
	// Why the process ends, once an ask ended it
	ended string
	stop  chan struct{}
	done  chan struct{}
}

// Announces this process in the record of the icebath processes of this user for as long as it runs, and answers the asks made of it:
// busy says what is under way in this process that an ask to end waits for, empty when nothing. End ends this process as a stop signal
// ends it, after which Close says why. Never nil: a record that can't be written leaves the process unseen by the others, which the error
// says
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
		err = errors.New("its lock is held by another process")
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
		return p, fmt.Errorf("This icebath could not register in the process list in %s, so updates and uninstalls from other icebath "+
			"processes can't reach it: %v.", folder(), err)
	}
	go p.watch()
	return p, nil
}

// Writes the record as it stands
func (p *Presence) save() error {
	data, err := json.Marshal(p.self)
	if err != nil {
		return err
	}
	return fsx.Write(recordPath(p.self.key), data, 0o600)
}

// Rewrites the record with the profile the process's window is on now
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

// This process as the record has it
func (p *Presence) Self() Process {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.self
}

// What asks of others told this process last, and a channel closed once they tell it more
func (p *Presence) Heard() (Told, <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.told, p.change
}

// Ends this process as a stop signal ends it, Close saying why
func (p *Presence) End(why string) {
	p.mu.Lock()
	first := p.ended == ""
	p.ended = why
	p.mu.Unlock()
	if first && p.end != nil {
		p.end()
	}
}

// Takes this process out of the record and says why it ended when an ask ended it. Nothing for a process that never announced itself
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

// Tells the windows of this process what an ask said
func (p *Presence) tell(told Told) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.told = told
	close(p.change)
	p.change = make(chan struct{})
}

// watch answers the asks that name this process, until Close.
// It reads the asks when the system reports a change in their folder (fsx.Watch), which happens when an ask is made, settled or removed.
// It also reads them every askPoll while it has answered an ask that is still open, because this process's own work and the asker's
// life can change without a change to the ask's file.
// It also looks every askPoll unless the watch is trusted (fsx.Watch.Trusted), for example on a share, and until the watch has passed
// its proof in this process. That look is one stat on the folder, and it reads the asks only when the folder's version changed or
// changed too recently to show a further change (fsx.Settled).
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
