package profile

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Shared lock and journal files for coordinating profile operations across processes.
const (
	actsLock    = "acts.lock"
	actsJournal = "acts.json"
)

// Profile operation kinds recorded in the journal.
const (
	actRename  = "rename"
	actDelete  = "delete"
	actReplace = "replace"
	actCreate  = "create"
)

// Profile operation states: requested (waiting for peers to pause), completed, or canceled.
const (
	actAsked = "asked"
	actDone  = "done"
	actOff   = "off"
)

// actWait is the maximum time to wait for another process's profile operation lock.
const actWait = 15 * time.Second

// ackWait is the maximum time to wait for other processes to pause work on a profile.
const ackWait = 10 * time.Second

// ackPoll is the interval between checking peer acknowledgment records.
const ackPoll = 100 * time.Millisecond

// ackTest is the interval between liveness checks on processes that have not yet acknowledged.
const ackTest = time.Second

// actsKept is the maximum number of entries retained in the journal.
const actsKept = 100

// act represents a single profile operation entry in the shared journal.
type act struct {
	Seq     int64  `json:"seq"`
	Kind    string `json:"kind"`
	Profile string `json:"profile"`
	// Target name for a rename operation.
	To    string `json:"to,omitempty"`
	State string `json:"state"`
	// Originating process key.
	By string `json:"by,omitempty"`
	// True once shared state (such as the session store) has been updated so restarting processes skip it.
	Settled bool      `json:"settled,omitempty"`
	At      time.Time `json:"at"`
}

// journal stores the sequence counter and recent profile operations.
type journal struct {
	Next int64 `json:"next"`
	Acts []act `json:"acts"`
}

// following tracks this process's progress through the shared profile operation journal.
type following struct {
	mu sync.Mutex
	// Last applied sequence number and last acknowledged requested sequence number.
	applied, acked int64
	// Journal version stamp from the last read.
	seen string
	// Whether the journal timestamp was stable on the last read (fsx.Settled), so unstable reads are rechecked.
	trusted bool
	// Process key blocking subsequent journal entries, or empty if unblocked.
	blocker string
	// Local operation outcomes pending write to the journal.
	owed []owed
	// Sequence numbers originated by this process and not yet applied past.
	own []int64
	// Release callback for the profile write freeze held while following another process's operation.
	thaw func()
	// Profiles held by the current freeze
	frozen []string
}

// owed records an operation outcome that still needs to be written to the journal.
type owed struct {
	seqs    []int64
	state   string
	settled bool
}

func (p *Profiles) journalPath() string {
	return filepath.Join(p.config.Dir(), actsJournal)
}

// acknowledged returns the latest journal sequence number this process acknowledged, which its running record publishes as Acked.
func (f *following) acknowledged() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.acked
}

// begin initializes journal tracking on startup: it halts and freezes profiles with a requested operation and publishes this process's
// acknowledgment and start profile. It returns the sequence numbers of finished operations with cleanup still unsettled, for Activate
// to retry (repair).
func (f *following) begin(p *Profiles) []int64 {
	// Capture version before reading so concurrent writes trigger a subsequent catch-up.
	seen, trusted := fsx.Settled(p.journalPath())
	j, err := fsx.ReadJSON[journal](p.journalPath())
	if err != nil {
		log.Warn().Err(err).Msg("Failed to read profile operations journal")
	}
	// Pause profiles with an active requested operation so this process unhalts them once it finishes.
	applied := max(j.Next-1, 0)
	var held []act
	for _, a := range j.Acts {
		if a.State == actAsked && a.Kind != actCreate {
			p.Registry.halt(a.Profile)
			applied = min(applied, a.Seq-1)
			// Freeze profile directory writes while the originating process is still alive.
			if a.By != "" && running.Live(p.config.Dir(), a.By) {
				held = append(held, a)
			}
		}
	}
	p.hold(held...)
	f.mu.Lock()
	f.applied, f.acked = applied, max(j.Next-1, 0)
	f.seen, f.trusted = seen, trusted
	f.mu.Unlock()
	// Report our initial acknowledgment position to peer processes. Loading chose the profile this process opens on, so the same record
	// write records it as the start profile.
	start := p.config.Profile()
	p.acked(max(j.Next-1, 0), func(record *running.Process) { record.Start = start })
	var repairs []int64
	for _, a := range j.Acts {
		if a.State == actDone && !a.Settled {
			repairs = append(repairs, a.Seq)
		}
	}
	return repairs
}

// repair retries cleanup for the finished operations in seqs that the journal still shows unsettled, marking each settled once its
// cleanup succeeds. It holds p.acting, so the journal watch never applies one of them at the same time.
func (p *Profiles) repair(seqs []int64) {
	if len(seqs) == 0 {
		return
	}
	p.acting.Lock()
	defer p.acting.Unlock()
	j, err := fsx.ReadJSON[journal](p.journalPath())
	if err != nil {
		log.Warn().Err(err).Msg("Failed to read profile operations journal")
		return
	}
	for _, a := range j.Acts {
		if !slices.Contains(seqs, a.Seq) || a.State != actDone || a.Settled {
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

// settled marks sequence seq as settled in the journal.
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
		log.Debug().Err(err).Msg("Failed to mark profile operation as settled")
	}
}

// acked records the latest operation sequence number acknowledged by this process, applying each of more in the same record write.
func (p *Profiles) acked(seq int64, more ...func(record *running.Process)) {
	if self := p.Self(); self != nil {
		err := self.Update(func(record *running.Process) {
			record.Acked = seq
			for _, change := range more {
				change(record)
			}
		})
		if err != nil {
			log.Warn().Err(err).Msg("Failed to update process acknowledgment for profile operation")
		}
	}
}

// follow applies any new journal operations from other processes.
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

// catchUp flushes any pending outcomes and applies journal entries beyond this process's applied position.
// Caller must hold p.acting.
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
	// Keep our lock active while an operation outcome still needs to be written to the journal.
	p.Self().Keep("act owed", owing)
	path := p.journalPath()
	// Capture version before reading so concurrent writes trigger another pass.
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
		// Resolve orphaned operations from dead processes based on filesystem state.
		if a.State == actAsked && !mine && a.By != "" && !running.Live(p.config.Dir(), a.By) {
			a.State = p.orphaned(a)
		}
		if a.State == actAsked {
			// Operations are serialized, so stop work on all consecutive entries from the blocking process.
			if !mine {
				blocker = a.By
				before := acked
				var held []act
				for _, next := range j.Acts[i:] {
					if next.State != actAsked || next.By != a.By || slices.Contains(own, next.Seq) {
						break
					}
					if next.Seq > acked {
						p.stop(next)
						acked = next.Seq
					}
					held = append(held, next)
				}
				// Freeze after stopping every profile in the peer operation so shutdown flushes can still write.
				p.hold(held...)
				if acked > before {
					p.acked(acked)
				}
			}
			break
		}
		if !mine {
			if a.Seq > acked {
				p.stop(a)
				p.hold(a)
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
	// Releases the write freeze once no live process has an active operation pending.
	if blocker == "" || !running.Live(p.config.Dir(), blocker) {
		p.unhold()
	}
}

// orphaned resolves an unfinished operation from a terminated process by inspecting profile directories.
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
		log.Warn().Err(err).Msg("Failed to resolve orphaned profile operation in journal")
		return actAsked
	}
	return kept
}

// stop halts new work on the target profile and stops active services.
func (p *Profiles) stop(a act) {
	if a.Kind == actCreate {
		return
	}
	p.Registry.halt(a.Profile)
	if err := p.Registry.Stop(a.Profile); err != nil {
		log.Warn().Str("profile", a.Profile).Err(err).Msg("Failed to stop active work for profile during peer operation")
	}
}

// hold freezes writes to all target profile directories while following another process's operation.
func (p *Profiles) hold(acts ...act) {
	var want []string
	for _, a := range acts {
		if a.Kind != actCreate && a.By != "" && a.Profile != "" && !slices.Contains(want, a.Profile) {
			want = append(want, a.Profile)
		}
	}
	if len(want) == 0 {
		return
	}
	p.journal.mu.Lock()
	var added []string
	for _, name := range want {
		if !slices.Contains(p.journal.frozen, name) {
			added = append(added, name)
		}
	}
	if len(added) == 0 && p.journal.thaw != nil {
		p.journal.mu.Unlock()
		return
	}
	old := p.journal.thaw
	p.journal.thaw = nil
	frozen := append(slices.Clone(p.journal.frozen), added...)
	p.journal.frozen = frozen
	p.journal.mu.Unlock()
	if old != nil {
		old()
	}
	release := p.Registry.freeze(slices.Clone(frozen))
	p.journal.mu.Lock()
	prev := p.journal.thaw
	p.journal.thaw = release
	p.journal.mu.Unlock()
	if prev != nil {
		prev()
	}
}

// unhold releases any active profile directory write freeze.
func (p *Profiles) unhold() {
	p.journal.mu.Lock()
	release := p.journal.thaw
	p.journal.thaw = nil
	p.journal.frozen = nil
	p.journal.mu.Unlock()
	if release != nil {
		release()
	}
}

// resume restarts services stopped for a canceled profile operation. While the User hooks wait for Activate it leaves them to it, since
// Activate runs them for every profile in use.
func (p *Profiles) resume(a act) {
	p.Registry.unhalt(a.Profile)
	if a.Kind == actCreate || !p.Using(a.Profile) {
		return
	}
	ctx, ready := p.hooked()
	if !ready {
		return
	}
	if err := p.Registry.Use(ctx, a.Profile); err != nil {
		log.Warn().Str("profile", a.Profile).Err(err).Msg("Failed to resume profile services")
	}
}

// apply updates local state and windows for a completed peer operation.
func (p *Profiles) apply(a act) {
	defer p.Registry.unhalt(a.Profile)
	p.config.Forget(a.Profile)
	switch a.Kind {
	case actRename:
		if p.Start() == a.Profile {
			if err := p.config.Use(a.To); err != nil {
				log.Warn().Str("profile", a.To).Err(err).Msg("Failed to switch startup profile to renamed name")
			}
		}
		if _, err := p.Registry.Move(a.Profile, a.To); err != nil {
			log.Warn().Str("profile", a.To).Err(err).Msg("Failed to move local state for renamed profile")
		} else if !a.Settled {
			p.settled(a.Seq)
		}
		p.moved(a.Profile, a.To, "")
	case actDelete:
		if err := p.Registry.Delete(a.Profile); err != nil {
			log.Warn().Str("profile", a.Profile).Err(err).Msg("Failed to remove local state for deleted profile")
		} else if !a.Settled {
			p.settled(a.Seq)
		}
		if p.Start() == a.Profile {
			if err := p.config.Use(Default); err != nil {
				log.Warn().Err(err).Msg("Failed to switch to default profile")
			}
		}
		p.gone(a.Profile)
	case actReplace:
		p.resume(a)
	}
}

// Asking identifies the window that asks for a profile operation and whether to proceed when other windows hold the profile.
type Asking struct {
	Window string
	Others bool
}

// act runs a serialized profile operation across all processes, coordinating pauses and recording the outcome in the journal.
// It returns the count of other windows holding the profile if the operation should confirm first. Canceling ctx ends the waits for
// the operation lock and for peers to pause, leaving nothing held and nothing changed.
func (p *Profiles) act(ctx context.Context, kind string, names []string, to string, by Asking, check func() error,
	work func() (bool, error)) (int, error) {
	// Acquires the shared lock first so this process can continue applying peer operations while waiting.
	lock := filepath.Join(p.config.Dir(), actsLock)
	release, err := fsx.Lock(ctx, lock, actWait)
	var (
		foreign *fsx.ForeignLockError
		unsafe  *fsx.UnsafeLockError
	)
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded):
		return 0, &ValueError{"Another icebath process is changing a profile. Try again once it finishes."}
	case errors.As(err, &foreign), errors.As(err, &unsafe):
		// A lock left by icebath running as another account (often root) is replaced only once it is proven free, never removed
		// while it may be held, so the refusal names the recovery.
		return 0, &ValueError{"No profile changed. " + err.Error()}
	case errors.Is(err, fs.ErrPermission):
		return 0, &ValueError{fmt.Sprintf("This account cannot create %s, so no profile changed. Make sure the icebath data folder %s "+
			"belongs to this account and try again.", lock, p.config.Dir())}
	case err != nil:
		return 0, err
	}
	defer release()
	p.acting.Lock()
	defer p.acting.Unlock()
	// Keep our lock file active so peer processes do not treat this operation as orphaned.
	p.Self().Keep("act", true)
	defer p.Self().Keep("act", false)
	// Catch up on prior peer operations before appending our own.
	p.catchUp()
	// Release any stale peer freeze before acquiring our own lock.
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
		// Prevent new work from starting on these profiles until the operation finishes.
		p.Registry.halt(names...)
		defer p.Registry.unhalt(names...)
		if err := p.waitStopped(ctx, seqs[len(seqs)-1], names); err != nil {
			p.finish(seqs, actOff, false)
			return 0, err
		}
		for _, name := range names {
			if err := p.Registry.Stop(name); err != nil {
				log.Warn().Str("profile", name).Err(err).Msg("Failed to stop active work before modifying profile directory")
			}
		}
		// Abort if new active work started between the initial check and stopping.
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
	// Freeze profile writes while modifying directories, releasing before recording the outcome.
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

// held returns why a profile directory cannot be modified right now, or an empty string if unblocked.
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

// announce appends one journal entry per profile and returns their assigned sequence numbers.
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
		return nil, fmt.Errorf("failed to write profile operations journal: %w", err)
	}
	p.journal.mu.Lock()
	p.journal.acked = max(p.journal.acked, seqs[len(seqs)-1])
	p.journal.own = append(p.journal.own, seqs...)
	acked := p.journal.acked
	p.journal.mu.Unlock()
	p.acked(acked)
	return seqs, nil
}

// finish writes the operation outcome to the journal and queues a retry if the write fails.
func (p *Profiles) finish(seqs []int64, state string, settled bool) {
	if len(seqs) == 0 {
		return
	}
	if err := p.conclude(seqs, state, settled); err != nil {
		log.Warn().Err(err).Msg("Failed to record profile operation outcome in journal")
		p.journal.mu.Lock()
		p.journal.owed = append(p.journal.owed, owed{seqs: seqs, state: state, settled: settled})
		p.journal.mu.Unlock()
		p.Self().Keep("act owed", true)
		return
	}
	p.catchUp()
}

// conclude updates the status and settled flag for seqs in the journal.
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

// waitStopped waits up to ackWait for all live peer processes to acknowledge seq. It re-reads the process records when their folder
// changes, every ackTest to notice peers that exited without updating it, and every ackPoll while change notifications do not cover the
// folder.
func (p *Profiles) waitStopped(ctx context.Context, seq int64, names []string) error {
	me, dir := p.Self().Key(), p.config.Dir()
	stalled := func() bool {
		for _, other := range running.List(dir) {
			if other.Key != me && other.Acked < seq {
				return true
			}
		}
		return false
	}
	if !stalled() {
		return nil
	}
	watch := fsx.NewWatch(running.Folder(dir))
	defer watch.Close()
	deadline := time.NewTimer(ackWait)
	defer deadline.Stop()
	test := time.NewTicker(ackTest)
	defer test.Stop()
	for {
		// Re-check after arming the watch, so a change between the first read and the watch is not missed.
		if !stalled() {
			return nil
		}
		var poll <-chan time.Time
		if !watch.Works() {
			poll = time.After(ackPoll)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			if !stalled() {
				return nil
			}
			return &ValueError{fmt.Sprintf("Another icebath process did not stop work on %s in time, so nothing changed. Try again.",
				strings.Join(names, ", "))}
		case <-watch.Changed():
		case <-test.C:
		case <-poll:
		}
	}
}
