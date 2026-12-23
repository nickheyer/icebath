package runner

import (
	"context"
	"path/filepath"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// followPoll is how often FollowRuns and FollowServices look again while file notifications cannot be trusted to report the changes
// another icebath process makes.
const followPoll = 2 * time.Second

// moves broadcasts that this process changed a run: saved a run record, wrote a run ledger, or halted or freed runs for a pause. The zero
// value is ready to use.
type moves struct {
	mu sync.Mutex
	// ch closes at the next change, and stays nil until someone waits for one
	ch chan struct{}
}

// next returns the channel that closes at the next change.
func (m *moves) next() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ch == nil {
		m.ch = make(chan struct{})
	}
	return m.ch
}

// tell closes the channel next returned, waking every follower, without blocking.
func (m *moves) tell() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ch != nil {
		close(m.ch)
		m.ch = nil
	}
}

// FollowRuns calls look at once and again each time profile's runs may have changed in this or another icebath process, until ctx ends,
// which returns nil, or look returns an error, which FollowRuns returns. This process's own run records, ledger writes, pauses, service
// changes and settings changes wake it at once. Another process's reach it through file notifications on the profile's runs folder,
// which is read again every two seconds while those notifications cannot be trusted. look decides whether anything it reads differs
// from what it sent.
func (r *Runner) FollowRuns(ctx context.Context, profile string, look func() error) error {
	folder := r.folder(profile)
	watch := fsx.NewWatch(folder, filepath.Join(folder, "live"))
	defer watch.Close()
	settings := make(chan struct{}, 1)
	stop := r.config.Follow(func() { told(settings) })
	defer stop()
	return follow(ctx, watch, settings, func() (<-chan struct{}, <-chan struct{}) { return r.moves.next(), r.serviceWake() }, look)
}

// FollowServices calls look at once and again each time what Services reports may have changed, until ctx ends, which returns nil, or
// look returns an error, which FollowServices returns. A change of a service in this process, readiness included, and another icebath
// process starting or exiting wake it at once. A change another process publishes reaches it through file notifications on the shared
// services folder, which is read again every two seconds while those notifications cannot be trusted.
func (r *Runner) FollowServices(ctx context.Context, look func() error) error {
	folder := r.servicesFolder()
	watch := fsx.NewWatch(folder, filepath.Join(folder, "live"))
	defer watch.Close()
	return follow(ctx, watch, nil, func() (<-chan struct{}, <-chan struct{}) { return r.serviceWake(), r.Shifted() }, look)
}

// ServicesMoved returns a channel that closes at the next change of a background service of this process: one starting, stopping,
// becoming ready or unready, or failing.
func (r *Runner) ServicesMoved() <-chan struct{} {
	return r.serviceWake()
}

// told signals ch without blocking, keeping at most one signal pending.
func told(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// follow runs look, then waits for ctx, a file notification of watch, a signal on settings (nil for none) or one of the channels wakes
// returns, polling every followPoll while watch cannot be trusted. The channels are taken before look runs, so a change made while look
// reads is never missed.
func follow(ctx context.Context, watch *fsx.Watch, settings <-chan struct{}, wakes func() (<-chan struct{}, <-chan struct{}),
	look func() error) error {
	for {
		first, second := wakes()
		if err := look(); err != nil {
			return err
		}
		var timer *time.Timer
		var poll <-chan time.Time
		if !watch.Trusted() {
			timer = time.NewTimer(followPoll)
			poll = timer.C
		}
		select {
		case <-ctx.Done():
		case <-watch.Changed():
		case <-settings:
		case <-first:
		case <-second:
		case <-poll:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}
