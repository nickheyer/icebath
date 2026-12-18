package profile

import (
	"context"
	"sync"
)

// starting holds the start work Load leaves for Activate, which a run that only prints help or answers shell completion never does.
type starting struct {
	mu sync.Mutex
	// Set by a Load that succeeded
	loaded bool
	// Set by Peek, after which Close writes nothing either
	peeked bool
	// Set once Activate ran or Close began, so a later Activate does nothing
	done bool
	// Set when Load settled every folder, running as root or elevated on Windows
	whole bool
	// Folders already settled by Load, left alone by Activate
	settled []string
	// Journal sequence numbers of finished operations with cleanup left unsettled when Load read the journal
	repairs []int64
	// Ends the context the User hooks run under: set by Activate, called by Close
	stop context.CancelFunc
	// Held while Activate runs and while Close runs, so Close waits for a running Activate
	running sync.Mutex
}

// Activate runs, once, the start work Load leaves for the moment this process first runs something. It settles folder permissions
// beyond the folders Load settled, retries cleanup for finished renames and deletes, and runs the User hooks for every profile in use at
// that moment. From then on every refresh runs User hooks for profiles that come into use. The hooks run under a context derived from
// ctx, the process context, which Close ends. It is safe from any goroutine, and calls before Load, after Peek, after the first, or after
// Close do nothing.
func (p *Profiles) Activate(ctx context.Context) {
	p.start.running.Lock()
	defer p.start.running.Unlock()
	p.start.mu.Lock()
	if !p.start.loaded || p.start.done {
		p.start.mu.Unlock()
		return
	}
	hooks, stop := context.WithCancel(ctx)
	p.start.done, p.start.stop = true, stop
	whole, settled, repairs := p.start.whole, p.start.settled, p.start.repairs
	p.start.settled, p.start.repairs = nil, nil
	p.start.mu.Unlock()
	if !whole {
		p.settleRest(settled)
	}
	p.repair(repairs)
	p.windows.mu.Lock()
	p.windows.waiting, p.windows.hooks = false, hooks
	p.windows.mu.Unlock()
	p.refresh()
}
