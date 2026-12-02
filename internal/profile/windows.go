package profile

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Folder of the settings folder where each window of this computer working on a profile keeps its record and the lock that proves it is
// still open, whichever icebath it reaches
const windowsFolder = "windows"

const (
	windowRecordExt = ".json"
	windowLockExt   = ".lock"
	// Lock every icebath takes while it renames or deletes a profile, and while it catches up with one another icebath renamed or deleted
	movingLock = "moving.lock"
)

// Pause between looks at the folders of the profiles this process works on, for one another icebath renamed or deleted
const followPoll = time.Second

// Longest a rename or delete waits for one under way in another icebath
const movingWait = 15 * time.Second

// Id a window names itself with, which names its record: hex digits
var windowShape = regexp.MustCompile(`^[0-9a-f]{1,64}$`)

// What became of the profile a window works on: it was renamed to a name, or it was deleted, which moves the window to the default profile
type Change struct {
	Renamed string
	Deleted bool
}

// One window working on a profile through this server for as long as it attends: the record and lock that tell every icebath of this
// computer so, and what became of its profile since it last looked
type Attendance struct {
	p      *Profiles
	window string
	key    string
	mu     sync.Mutex
	on     string
	told   []Change
	closed bool
	// Signals a change told, never blocking the teller
	ready   chan struct{}
	release func()
}

// What a window's record says: the window, the profile it works on and the icebath that keeps it
type windowRecord struct {
	Window  string    `json:"window"`
	Profile string    `json:"profile"`
	PID     int       `json:"pid"`
	Since   time.Time `json:"since"`
}

// Windows working on profiles through this server, and the folders of the profiles this process works on as it last saw them, which a
// rename moves and a delete takes away
type windows struct {
	mu   sync.Mutex
	here map[*Attendance]struct{}
	// Folder of each profile this process works on, by name; kept under the moving lock of the Profiles
	seen map[string]os.FileInfo
	// Ends the watch of the folders, nil before it starts
	stop context.CancelFunc
	done chan struct{}
}

func (p *Profiles) windowsDir() string {
	return filepath.Join(p.config.Dir(), windowsFolder)
}

// Has the window work on the profile until the attendance closes, which every icebath of this computer counts as long as this process
// runs: its record and lock go with the window, and with the process however it ends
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
	p.moving.Lock()
	defer p.moving.Unlock()
	a := &Attendance{p: p, window: window, key: window + "-" + strs.Random(6), on: canon, ready: make(chan struct{}, 1)}
	release, free, err := fsx.TryLock(a.path(windowLockExt))
	if err != nil {
		return nil, err
	}
	if !free {
		return nil, errors.New("Another icebath holds the record of this window, so it can't work on a profile here. Open the window again.")
	}
	a.release = release
	if err := a.write(); err != nil {
		os.Remove(a.path(windowLockExt))
		release()
		return nil, err
	}
	p.windows.mu.Lock()
	p.windows.here[a] = struct{}{}
	p.windows.mu.Unlock()
	p.see(canon)
	p.watch()
	return a, nil
}

func (a *Attendance) path(ext string) string {
	return filepath.Join(a.p.windowsDir(), a.key+ext)
}

// Writes the window's record as it stands, which other icebaths read for the profile it works on; the caller holds the attendance or has
// not handed it out yet
func (a *Attendance) write() error {
	record := windowRecord{Window: a.window, Profile: a.on, PID: os.Getpid(), Since: time.Now()}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return fsx.Write(a.path(windowRecordExt), data, 0o600)
}

// Profile the window works on now
func (a *Attendance) Profile() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.on
}

// Signals each change of the window's profile, which Changes then hands over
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

// Moves the window to the profile, telling it what became of the one it was on unless the change is none, and rewrites its record for the
// other icebaths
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
	if err := a.write(); err != nil {
		log.Debug().Str("window", a.window).Err(err).Msg("window record write failed")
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

// Ends the attendance: the window no longer counts anywhere. Closing again does nothing
func (a *Attendance) Close() {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.closed = true
	os.Remove(a.path(windowRecordExt))
	os.Remove(a.path(windowLockExt))
	a.mu.Unlock()
	a.p.windows.mu.Lock()
	delete(a.p.windows.here, a)
	a.p.windows.mu.Unlock()
	a.release()
}

// Windows of this computer working on each profile, by name, through any icebath and its server, the window named left out. A record whose
// icebath let go of its lock is of a window gone with it, and is cleared
func (p *Profiles) Windows(except string) map[string]int {
	p.windows.mu.Lock()
	own := map[string]bool{}
	for a := range p.windows.here {
		own[a.key] = true
	}
	p.windows.mu.Unlock()
	matches, _ := filepath.Glob(filepath.Join(p.windowsDir(), "*"+windowRecordExt))
	// A window that switched a moment ago may have two records for a while: it counts on the profile its newest one names
	newest := map[string]windowRecord{}
	for _, path := range matches {
		key := strings.TrimSuffix(filepath.Base(path), windowRecordExt)
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var record windowRecord
		if json.Unmarshal(data, &record) != nil || record.Window == "" {
			continue
		}
		if !own[key] {
			lock := filepath.Join(p.windowsDir(), key+windowLockExt)
			release, free, err := fsx.TryLock(lock)
			if err != nil {
				continue
			}
			if free {
				// Its icebath let go of the lock: the window closed, or its icebath ended without closing it
				os.Remove(path)
				os.Remove(lock)
				release()
				continue
			}
		}
		if kept, ok := newest[record.Window]; !ok || record.Since.After(kept.Since) {
			newest[record.Window] = record
		}
	}
	counts := map[string]int{}
	for window, record := range newest {
		if window != except {
			counts[record.Profile]++
		}
	}
	return counts
}

// Lock of every icebath of this computer over renaming and deleting profiles, held until the release: a rename or delete waits for one
// under way in another icebath up to the timeout, and an icebath catching up with one waits for it to finish
func (p *Profiles) lockMoving(ctx context.Context, timeout time.Duration) (func(), error) {
	release, err := fsx.Lock(ctx, filepath.Join(p.windowsDir(), movingLock), timeout)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return nil, &ValueError{"Another icebath is renaming or deleting a profile. Try again once it finishes."}
	}
	return release, err
}

// Notes the folder of a profile this process works on, which the watch follows; the default profile is never renamed or deleted. The
// caller holds the moving lock of the Profiles
func (p *Profiles) see(name string) {
	if name == Default || name == "" {
		return
	}
	if _, known := p.windows.seen[name]; known {
		return
	}
	if info, err := os.Stat(p.Dir(name)); err == nil {
		p.windows.seen[name] = info
	}
}

// The windows here on a renamed profile work on its new name from now on, and its folder is followed under that name. Each is told so but
// the window that asked for the rename, which follows it on its own. The caller holds the moving lock of the Profiles
func (p *Profiles) moved(old, renamed, asker string) {
	if info, known := p.windows.seen[old]; known {
		delete(p.windows.seen, old)
		p.windows.seen[renamed] = info
	}
	for _, a := range p.attending(old) {
		change := Change{Renamed: renamed}
		if a.window == asker {
			change = Change{}
		}
		a.tell(change, renamed)
	}
}

// The windows here on a deleted profile work on the default profile from now on, each told so. The caller holds the moving lock of the
// Profiles
func (p *Profiles) gone(name string) {
	delete(p.windows.seen, name)
	for _, a := range p.attending(name) {
		a.tell(Change{Deleted: true}, Default)
	}
}

// Windows here working on the profile
func (p *Profiles) attending(name string) []*Attendance {
	p.windows.mu.Lock()
	defer p.windows.mu.Unlock()
	var out []*Attendance
	for a := range p.windows.here {
		if a.Profile() == name {
			out = append(out, a)
		}
	}
	return out
}

// Starts watching, once, the folders of the profiles this process works on: the profile in use and those its windows attend
func (p *Profiles) watch() {
	p.windows.mu.Lock()
	defer p.windows.mu.Unlock()
	if p.windows.stop != nil {
		return
	}
	ctx, stop := context.WithCancel(context.Background())
	p.windows.stop, p.windows.done = stop, make(chan struct{})
	go func() {
		defer close(p.windows.done)
		tick := time.NewTicker(followPoll)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				p.look(ctx)
			}
		}
	}()
}

// Stops watching the folders of the profiles and ends the attendance of every window still here, so none of them counts any longer
func (p *Profiles) Close() error {
	p.windows.mu.Lock()
	stop, done := p.windows.stop, p.windows.done
	p.windows.stop = nil
	attending := slices.Collect(maps.Keys(p.windows.here))
	p.windows.mu.Unlock()
	if stop != nil {
		stop()
		<-done
	}
	for _, a := range attending {
		a.Close()
	}
	// A process running as root gives what it wrote meanwhile to the owner its home names, as it did when it started
	if h := Settled(p.config); h.Owned() && os.Geteuid() == 0 {
		if _, problems := Settle(p.config); len(problems) > 0 {
			return errors.New(strings.Join(problems, " "))
		}
	}
	return nil
}

// Looks once at the folder of each profile this process works on. One gone from its place was renamed by another icebath when its folder
// is under another name now, and deleted when it is nowhere: this process catches up once that icebath finished, its windows told
func (p *Profiles) look(ctx context.Context) {
	p.moving.Lock()
	defer p.moving.Unlock()
	worked := map[string]bool{p.Active(): true}
	p.windows.mu.Lock()
	for a := range p.windows.here {
		worked[a.Profile()] = true
	}
	p.windows.mu.Unlock()
	for name := range maps.Keys(worked) {
		p.see(name)
	}
	for _, name := range slices.Sorted(maps.Keys(p.windows.seen)) {
		if !worked[name] {
			delete(p.windows.seen, name)
			continue
		}
		before := p.windows.seen[name]
		if info, err := os.Stat(p.Dir(name)); err == nil && os.SameFile(before, info) {
			continue
		} else if err == nil {
			// A folder of the name that is not the one this process worked on took its place, such as one restored over it: the profile is
			// the same, read afresh
			p.windows.seen[name] = info
			p.config.Forget(name)
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		release, err := p.lockMoving(ctx, -1)
		if err != nil {
			return
		}
		p.catchUp(name, before)
		release()
	}
}

// Catches up with what another icebath did to a profile this process works on, once it finished: a rename moves what this process keeps
// of it to the new name, which its windows and the profile in use follow; a delete stops what this process runs of it and moves them to
// the default profile. Moving what already moved and removing what is already gone is no failure, so the features' hooks run here too
func (p *Profiles) catchUp(name string, folder os.FileInfo) {
	if fsx.Exists(p.Dir(name)) {
		return
	}
	renamed := ""
	if names, err := p.List(); err == nil {
		for _, other := range names {
			if info, err := os.Stat(p.Dir(other)); other != Default && err == nil && os.SameFile(folder, info) {
				renamed = other
				break
			}
		}
	}
	if err := p.Registry.Stop(name); err != nil {
		log.Warn().Str("profile", name).Err(err).Msg("what ran for a profile another icebath moved could not all be stopped")
	}
	p.config.Forget(name)
	if renamed == "" {
		if err := p.Registry.Delete(name); err != nil {
			log.Warn().Str("profile", name).Err(err).
				Msg("what this icebath kept of a profile another icebath deleted could not all be removed")
		}
		if p.Active() == name {
			if err := p.use(Default); err != nil {
				log.Warn().Err(err).Msg("the default profile could not be put in use")
			}
		}
		p.gone(name)
		return
	}
	if p.Active() == name {
		if err := p.use(renamed); err != nil {
			log.Warn().Str("profile", renamed).Err(err).Msg("a renamed profile could not be put in use under its new name")
		}
	}
	if _, err := p.Registry.Move(name, renamed); err != nil {
		log.Warn().Str("profile", renamed).Err(err).Msg("what this icebath kept of a renamed profile could not all move")
	}
	p.moved(name, renamed, "")
}
