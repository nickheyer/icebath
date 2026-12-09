package profile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// The lock held during an act on a profile's folder, and the journal of acts every process reads
const (
	actsLock    = "acts.lock"
	actsJournal = "acts.json"
)

// Kinds of act on a profile's folder
const (
	actRename  = "rename"
	actDelete  = "delete"
	actReplace = "replace"
	actCreate  = "create"
)

// States of an act: every process asked to stop its work on the profile, done, or called off
const (
	actAsked = "asked"
	actDone  = "done"
	actOff   = "off"
)

// Longest an act waits for one another process makes
const actWait = 15 * time.Second

// Longest an act waits for every other process of the settings folder to stop its work on the profile
const ackWait = 10 * time.Second

// Pause between looks at whether the other processes stopped their work, each one look at the folder of their records
const ackPoll = 100 * time.Millisecond

// How often an act that waits for the other processes tests whether those it waits for still run
const ackTest = time.Second

// Most acts the journal keeps, the oldest going first
const actsKept = 100

// One act on a profile's folder as the journal keeps it
type act struct {
	Seq     int64  `json:"seq"`
	Kind    string `json:"kind"`
	Profile string `json:"profile"`
	// New name of a renamed profile
	To    string `json:"to,omitempty"`
	State string `json:"state"`
	// Key of the process that made it
	By string `json:"by,omitempty"`
	// Shared data, such as the session store, was updated for it, so a starting process does not redo it
	Settled bool      `json:"settled,omitempty"`
	At      time.Time `json:"at"`
}

// The journal of acts
type journal struct {
	Next int64 `json:"next"`
	Acts []act `json:"acts"`
}

// How far this process followed the journal
type following struct {
	mu sync.Mutex
	// Last act this process applied, and last asked act it stopped its work for
	applied, acked int64
	// Version of the journal last read
	seen string
	// Whether the journal was settled when last read (fsx.Settled): one read while it was not is read again, as two writes within one
	// tick of its times can leave its version as it was
	trusted bool
	// Key of the process whose act asked of the others holds up the ones after it, empty for none: the journal is read again unchanged
	// once that process no longer runs, as it may have ended before it finished
	blocker string
	// How acts of this process went that the journal could not be told yet
	owed []owed
	// Numbers of the acts this process made and has not passed yet: they are its own whatever the journal says of who made them
	own []int64
	// Release of the hold on what this process writes into the folders of profiles, taken while it follows an act another process has
	// under way (hold), nil while it holds nothing
	thaw func()
}

// How acts of this process went
type owed struct {
	seqs    []int64
	state   string
	settled bool
}

func (p *Profiles) journalPath() string {
	return filepath.Join(p.config.Dir(), actsJournal)
}

// Position of the journal this process reached
func (f *following) position() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.applied
}

// Skips the acts already in the journal, and redoes the shared updates of those still unsettled
func (f *following) begin(p *Profiles) {
	// The version is taken before the read, so an act written between the two moves it again and follow reads it
	seen, trusted := fsx.Settled(p.journalPath())
	j, err := fsx.ReadJSON[journal](p.journalPath())
	if err != nil {
		log.Warn().Err(err).Msg("The journal of acts on profiles could not be read")
	}
	// An act asked and still under way halts its profile here too, and is followed from there, so its end lets the profile go again
	applied := max(j.Next-1, 0)
	for _, a := range j.Acts {
		if a.State == actAsked && a.Kind != actCreate {
			p.Registry.halt(a.Profile)
			applied = min(applied, a.Seq-1)
			// What this process writes into the folders of profiles holds still while the process that acts still runs, until the act is
			// followed here
			if a.By != "" && running.Live(p.config.Dir(), a.By) {
				p.hold(a)
			}
		}
	}
	f.mu.Lock()
	f.applied, f.acked = applied, max(j.Next-1, 0)
	f.seen, f.trusted = seen, trusted
	f.mu.Unlock()
	// A process that acts waits for this one to say how far it stopped its work
	p.acked(max(j.Next-1, 0))
	for _, a := range j.Acts {
		if a.State != actDone || a.Settled {
			continue
		}
		var err error
		switch a.Kind {
		case actRename:
			_, err = p.Registry.Move(a.Profile, a.To)
		case actDelete:
			if !p.config.Exists(a.Profile) {
				err = p.Registry.Delete(a.Profile)
			}
		}
		if err == nil {
			p.settled(a.Seq)
		}
	}
}

// Marks the act settled in the journal
func (p *Profiles) settled(seq int64) {
	err := fsx.UpdateJSON(p.journalPath(), 0o600, func(j *journal) error {
		for i := range j.Acts {
			if j.Acts[i].Seq == seq {
				j.Acts[i].Settled = true
			}
		}
		return nil
	})
	if err != nil {
		log.Debug().Err(err).Msg("An act on a profile could not be marked settled")
	}
}

// Writes in this process's record how far it stopped its work for the acts asked of it
func (p *Profiles) acked(seq int64) {
	if self := p.Self(); self != nil {
		if err := self.Update(func(record *running.Process) { record.Acked = seq }); err != nil {
			log.Warn().Err(err).Msg("This process could not say it stopped its work for an act on a profile")
		}
	}
}

// Applies new acts of other processes: stops work on a profile when asked, and follows it once the act is done. An unchanged journal is
// one look at the file, and one test of the lock of the process whose act holds the others up while one does
func (p *Profiles) follow() {
	version := fsx.Version(p.journalPath())
	p.journal.mu.Lock()
	unchanged, blocker := version == p.journal.seen && p.journal.trusted && len(p.journal.owed) == 0, p.journal.blocker
	p.journal.mu.Unlock()
	if unchanged && (blocker == "" || running.Live(p.config.Dir(), blocker)) {
		return
	}
	p.acting.Lock()
	defer p.acting.Unlock()
	p.catchUp()
}

// Applies the acts of other processes the journal holds past where this process reached, p.acting held: from follow, and from act before
// it adds its own, so an act another process finished a moment before is followed here before this process's own act moves past it. How
// an act of this process went is written first where the journal could not be told before
func (p *Profiles) catchUp() {
	p.journal.mu.Lock()
	unwritten := p.journal.owed
	p.journal.owed = nil
	p.journal.mu.Unlock()
	owing := false
	for _, o := range unwritten {
		if err := p.conclude(o.seqs, o.state, o.settled); err != nil {
			p.journal.mu.Lock()
			p.journal.owed = append(p.journal.owed, o)
			p.journal.mu.Unlock()
			owing = true
		}
	}
	// An act the journal still holds as asked is this process's to end, so it goes on looking at its lock file
	p.Self().Keep("act owed", owing)
	path := p.journalPath()
	// The version is taken before the read, so an act written between the two moves it again and the next look reads it
	version, settled := fsx.Settled(path)
	j, err := fsx.ReadJSON[journal](path)
	if err != nil {
		return
	}
	p.journal.mu.Lock()
	p.journal.seen, p.journal.trusted = version, settled
	applied, acked := p.journal.applied, p.journal.acked
	own := slices.Clone(p.journal.own)
	p.journal.mu.Unlock()
	me := p.Self().Key()
	blocker := ""
	for i, a := range j.Acts {
		if a.Seq <= applied {
			continue
		}
		mine := a.By != "" && a.By == me || slices.Contains(own, a.Seq)
		// An act whose process ended before it finished is settled by what its folders show, so the acts after it go on
		if a.State == actAsked && !mine && a.By != "" && !running.Live(p.config.Dir(), a.By) {
			a.State = p.orphaned(a)
		}
		if a.State == actAsked {
			// The acts after it wait for it, as one act runs at a time. An act on several profiles adds an asked act for each, one after
			// another, and its process waits until every process stopped for the last of them, so each one is stopped here
			if !mine {
				blocker = a.By
				before := acked
				for _, next := range j.Acts[i:] {
					if next.State != actAsked || next.By != a.By || slices.Contains(own, next.Seq) {
						break
					}
					if next.Seq > acked {
						p.stop(next)
						acked = next.Seq
					}
				}
				if acked > before {
					p.acked(acked)
				}
			}
			break
		}
		if !mine {
			if a.Seq > acked {
				p.stop(a)
				acked = a.Seq
				p.acked(acked)
			}
			if a.State == actDone {
				p.apply(a)
			} else {
				p.resume(a)
			}
		}
		applied = a.Seq
	}
	p.journal.mu.Lock()
	p.journal.applied, p.journal.acked, p.journal.blocker = applied, max(acked, applied), blocker
	p.journal.own = slices.DeleteFunc(p.journal.own, func(seq int64) bool { return seq <= applied })
	p.journal.mu.Unlock()
	// The hold on what this process writes lasts while an act of a process that still runs is under way, and goes once every act it
	// stopped for is followed here or the process that made it ended
	if blocker == "" || !running.Live(p.config.Dir(), blocker) {
		p.unhold()
	}
}

// What became of an act whose process ended before it finished, written once in the journal under its lock: done where the change of its
// folders is there, otherwise called off. The state the journal holds after, asked still where it could not be written
func (p *Profiles) orphaned(a act) string {
	state := actOff
	switch a.Kind {
	case actRename:
		if !p.Exists(a.Profile) && p.Exists(a.To) {
			state = actDone
		}
	case actDelete:
		if !p.Exists(a.Profile) {
			state = actDone
		}
	case actCreate:
		if p.Exists(a.Profile) {
			state = actDone
		}
	}
	kept := actAsked
	err := fsx.UpdateJSON(p.journalPath(), 0o600, func(j *journal) error {
		for i := range j.Acts {
			if j.Acts[i].Seq != a.Seq {
				continue
			}
			if j.Acts[i].State == actAsked {
				j.Acts[i].State = state
			}
			kept = j.Acts[i].State
		}
		return nil
	})
	if err != nil {
		log.Warn().Err(err).Msg("An act on a profile whose terminal ended could not be settled in the journal")
		return actAsked
	}
	return kept
}

// Stops what this process runs for the profile of the act, before its folder moves, goes or is written over, and then holds still what
// it writes into the folders of profiles until it followed the act
func (p *Profiles) stop(a act) {
	if a.Kind == actCreate {
		return
	}
	// Nothing new starts on the profile here until the act ends
	p.Registry.halt(a.Profile)
	if err := p.Registry.Stop(a.Profile); err != nil {
		log.Warn().Str("profile", a.Profile).Err(err).Msg("Some work could not be stopped for a profile that another process is changing")
	}
	// The hold comes after the stop, so a run that writes a file as it stops is never held back by it
	p.hold(a)
}

// Holds still what this process writes into the folders of profiles while it follows an act of another process, so a line or a tree that
// a run here writes meanwhile waits and then lands on the profile that has its session once the act is done. One hold covers every act
// it follows at a time. An act of no known process takes no hold, because nothing settles it once its process ends. No act of this
// process runs meanwhile: the caller holds p.acting, or is the start of the process
func (p *Profiles) hold(a act) {
	if a.Kind == actCreate || a.By == "" {
		return
	}
	p.journal.mu.Lock()
	held := p.journal.thaw != nil
	p.journal.mu.Unlock()
	if held {
		return
	}
	release := p.Registry.freeze([]string{a.Profile})
	p.journal.mu.Lock()
	p.journal.thaw = release
	p.journal.mu.Unlock()
}

// Lets go of the hold that hold took, which does nothing while there is none
func (p *Profiles) unhold() {
	p.journal.mu.Lock()
	release := p.journal.thaw
	p.journal.thaw = nil
	p.journal.mu.Unlock()
	if release != nil {
		release()
	}
}

// resume restarts the work this process stopped for an act that was canceled
func (p *Profiles) resume(a act) {
	p.Registry.unhalt(a.Profile)
	if a.Kind == actCreate || !p.Using(a.Profile) {
		return
	}
	if err := p.Registry.Use(a.Profile); err != nil {
		log.Warn().Str("profile", a.Profile).Err(err).Msg("A profile's services could not all be resumed")
	}
}

// Applies a finished act here: a rename moves this process's data and windows to the new name, a delete drops the data and moves the
// windows to the default profile, and a replaced profile is read again
func (p *Profiles) apply(a act) {
	// New work may start on the profile once every feature here followed the act
	defer p.Registry.unhalt(a.Profile)
	p.config.Forget(a.Profile)
	switch a.Kind {
	case actRename:
		if p.Start() == a.Profile {
			if err := p.config.Use(a.To); err != nil {
				log.Warn().Str("profile", a.To).Err(err).Msg("A renamed profile could not be started on under its new name")
			}
		}
		if _, err := p.Registry.Move(a.Profile, a.To); err != nil {
			log.Warn().Str("profile", a.To).Err(err).Msg("Some local state for a renamed profile could not be moved")
		} else if !a.Settled {
			p.settled(a.Seq)
		}
		p.moved(a.Profile, a.To, "")
	case actDelete:
		if err := p.Registry.Delete(a.Profile); err != nil {
			log.Warn().Str("profile", a.Profile).Err(err).Msg("Some local state for a deleted profile could not be removed")
		} else if !a.Settled {
			p.settled(a.Seq)
		}
		if p.Start() == a.Profile {
			if err := p.config.Use(Default); err != nil {
				log.Warn().Err(err).Msg("The default profile could not be started on")
			}
		}
		p.gone(a.Profile)
	case actReplace:
		p.resume(a)
	}
}

// Who asks for an act: the window id of the asking terminal, which is not counted, and whether to go ahead while other terminals are on
// the profile
type Asking struct {
	Window string
	Others bool
}

// Runs one act on profile folders, one act at a time across all processes. It stops when other terminals are on the profiles (unless the
// asker goes ahead) or when work of them runs anywhere, has every other process stop its work on them, runs work, and records the outcome
// in the journal. It returns the count of other terminals that stopped it
func (p *Profiles) act(kind string, names []string, to string, by Asking, check func() error, work func() (bool, error)) (int, error) {
	// Wait for the shared lock first, so this process keeps applying other acts while it waits
	release, err := fsx.Lock(context.Background(), filepath.Join(p.config.Dir(), actsLock), actWait)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return 0, &ValueError{"The change did not start because another terminal is changing a profile. Try again when it finishes."}
	}
	if err != nil {
		return 0, err
	}
	defer release()
	p.acting.Lock()
	defer p.acting.Unlock()
	// A process with an act under way looks at its lock file for as long: read as ended, its act would be settled by another process
	p.Self().Keep("act", true)
	defer p.Self().Keep("act", false)
	// Acts of other processes made before this one are followed first, so its place in the journal never moves past one not followed here
	p.catchUp()
	// No other act is under way while this one holds the lock, so a hold left from following one ends here, before this act takes the one
	// hold this process has, which would wait for itself otherwise
	p.unhold()
	if check != nil {
		if err := check(); err != nil {
			return 0, err
		}
	}
	if kind != actCreate {
		counts, others := p.Windows(by.Window), 0
		for _, name := range names {
			others += counts[name]
		}
		if others > 0 && !by.Others {
			return others, nil
		}
	}
	if kind != actCreate {
		for _, name := range names {
			if !p.Exists(name) {
				continue
			}
			if why := p.held(name); why != "" {
				return 0, &ValueError{why}
			}
		}
	}
	if len(names) == 0 {
		_, err := work()
		return 0, err
	}
	seqs, err := p.announce(kind, names, to)
	if err != nil {
		return 0, err
	}
	if kind != actCreate {
		// Nothing new starts on the profiles here either until the act ends
		p.Registry.halt(names...)
		defer p.Registry.unhalt(names...)
		if err := p.waitStopped(seqs[len(seqs)-1], names); err != nil {
			p.finish(seqs, actOff, false)
			return 0, err
		}
		for _, name := range names {
			if err := p.Registry.Stop(name); err != nil {
				log.Warn().Str("profile", name).Err(err).Msg("Some of what runs for a profile could not be stopped before its folder changed")
			}
		}
		// A session taken or a reply started between the first look and the stop, here or in another process, calls the act off
		for _, name := range names {
			if !p.Exists(name) {
				continue
			}
			if why := p.held(name); why != "" {
				p.finish(seqs, actOff, false)
				for _, stopped := range names {
					p.resume(act{Kind: kind, Profile: stopped})
				}
				return 0, &ValueError{why}
			}
		}
	}
	// What every feature writes into the folders of the profiles holds still while they move, go or are written over, and lets go before
	// the journal says how the act went. A create moves no folder, so it holds nothing
	settled, err := func() (bool, error) {
		if kind != actCreate {
			defer p.Registry.freeze(names)()
		}
		return work()
	}()
	state := actDone
	if err != nil {
		state = actOff
	}
	p.finish(seqs, state, settled)
	if err != nil && kind != actCreate {
		for _, name := range names {
			p.resume(act{Kind: kind, Profile: name})
		}
	}
	return 0, err
}

// Why the profile's folder can't move or go now: what this process has under way for it, otherwise what another process has
func (p *Profiles) held(name string) string {
	if why := p.Registry.Holds(name); why != "" {
		return why
	}
	p.mu.Lock()
	elsewhere := p.elsewhere
	p.mu.Unlock()
	if elsewhere != nil {
		return elsewhere(name)
	}
	return ""
}

// Adds one journal entry per profile, marked asked (or done for a create), and returns their numbers
func (p *Profiles) announce(kind string, names []string, to string) ([]int64, error) {
	state := actAsked
	if kind == actCreate {
		state = actDone
	}
	me := p.Self().Key()
	var seqs []int64
	err := fsx.UpdateJSON(p.journalPath(), 0o600, func(j *journal) error {
		seqs = nil
		j.Next = max(j.Next, 1)
		for _, name := range names {
			seqs = append(seqs, j.Next)
			j.Acts = append(j.Acts, act{Seq: j.Next, Kind: kind, Profile: name, To: to, State: state, By: me, Settled: kind == actCreate,
				At: time.Now()})
			j.Next++
		}
		if len(j.Acts) > actsKept {
			j.Acts = slices.Delete(j.Acts, 0, len(j.Acts)-actsKept)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("the journal of acts on profiles could not be written: %w", err)
	}
	p.journal.mu.Lock()
	p.journal.acked = max(p.journal.acked, seqs[len(seqs)-1])
	p.journal.own = append(p.journal.own, seqs...)
	acked := p.journal.acked
	p.journal.mu.Unlock()
	p.acked(acked)
	return seqs, nil
}

// Writes how the act went in the journal, which every process follows, p.acting held. This process's place in the journal moves past the
// act as it reads the journal again, never past an act of another process it has not followed. Where the journal can't be written, the
// other processes hold their work on the profile until it says how the act went, so it is written again at each look at the journal
func (p *Profiles) finish(seqs []int64, state string, settled bool) {
	if len(seqs) == 0 {
		return
	}
	if err := p.conclude(seqs, state, settled); err != nil {
		log.Warn().Err(err).Msg("How an act on a profile went could not be written in the journal")
		p.journal.mu.Lock()
		p.journal.owed = append(p.journal.owed, owed{seqs: seqs, state: state, settled: settled})
		p.journal.mu.Unlock()
		p.Self().Keep("act owed", true)
		return
	}
	p.catchUp()
}

// Writes how the acts went in the journal
func (p *Profiles) conclude(seqs []int64, state string, settled bool) error {
	return fsx.UpdateJSON(p.journalPath(), 0o600, func(j *journal) error {
		for i := range j.Acts {
			if slices.Contains(seqs, j.Acts[i].Seq) {
				j.Acts[i].State, j.Acts[i].Settled = state, settled || j.Acts[i].Kind == actCreate
			}
		}
		return nil
	})
}

// Waits up to ten seconds for every other live process to stop its work for the act. The error names the profiles when one did not
func (p *Profiles) waitStopped(seq int64, names []string) error {
	me, dir := p.Self().Key(), p.config.Dir()
	deadline := time.Now().Add(ackWait)
	// The records are read again as their folder changes, which a process that stopped its work does as it says so in its record, and
	// once a second whatever the folder shows: they are read on every look while the folder changed too lately for its version to tell
	// a further change (running.Settled), and a process that ended without removing its record changes nothing there. The list leaves
	// out the processes that ended
	var waiting []string
	seen, trusted, tested := "", false, time.Now()
	for {
		if stamp, settled := running.Settled(dir); stamp != seen || !trusted || time.Since(tested) >= ackTest {
			seen, trusted, tested, waiting = stamp, settled, time.Now(), nil
			for _, other := range running.List(dir) {
				if other.Key != me && other.Acked < seq {
					waiting = append(waiting, other.Key)
				}
			}
		}
		if len(waiting) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return &ValueError{fmt.Sprintf("Another terminal did not stop its work on %s in time, so nothing changed. Try again.",
				strings.Join(names, ", "))}
		}
		time.Sleep(ackPoll)
	}
}
