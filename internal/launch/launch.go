// Package launch arms the startup and exit watchdogs and the restart-storm backoff of the server process.
package launch

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	launchconfig "github.com/lotekrelay/icebath/v2/internal/launch/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Launch holds the exit watchdog of the server process: a stop whose cleanup hangs still ends the process.
type Launch struct {
	config *config.Config
	// cleaning is true once shutdown cleanup starts, transferring watchdog responsibility.
	cleaning atomic.Bool
	// backstop returns when another watchdog has ended the process at the latest after a stop begins, nil when none guards it.
	backstop atomic.Pointer[func() time.Duration]
}

// New declares the startup and exit settings in cfg and returns the watchdogs that read them.
func New(cfg *config.Config) *Launch {
	launchconfig.Register(cfg)
	return &Launch{config: cfg}
}

// Signaled arms a 2x exit watchdog when ctx is canceled unless cleanup starts first, using kill to terminate child commands.
func (l *Launch) Signaled(ctx context.Context, kill func(), code func() int) (disarm func()) {
	var mu sync.Mutex
	var timer *time.Timer
	var stopped bool
	stopAfter := context.AfterFunc(ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		if !stopped {
			timer = l.watchdog(2*l.config.GetDuration(launchconfig.ExitWatchdog), true, kill, code)
		}
	})
	return func() {
		stopAfter()
		mu.Lock()
		stopped = true
		if timer != nil {
			timer.Stop()
		}
		mu.Unlock()
	}
}

// Cleaning marks shutdown as active and arms the exit watchdog, using kill to terminate child commands.
func (l *Launch) Cleaning(kill func(), code func() int) (disarm func()) {
	l.cleaning.Store(true)
	timer := l.watchdog(l.config.GetDuration(launchconfig.ExitWatchdog), false, kill, code)
	return func() {
		if timer != nil {
			timer.Stop()
		}
	}
}

// Backstopped makes the exit watchdog wait at least as long as backstop returns, so it never cuts short a watchdog that records why a
// stop hung, such as a server's shutdown watchdog.
func (l *Launch) Backstopped(backstop func() time.Duration) {
	l.backstop.Store(&backstop)
}

// watchdog ends the process after after unless it is zero: a stop whose cleanup step is wedged still exits. A signal-armed watchdog
// yields to the one cleanup arms, and neither fires before the backstop handed over by Backstopped.
func (l *Launch) watchdog(after time.Duration, signaled bool, kill func(), code func() int) *time.Timer {
	if after <= 0 {
		return nil
	}
	if backstop := l.backstop.Load(); backstop != nil {
		after = max(after, (*backstop)())
	}
	return time.AfterFunc(after, func() {
		if signaled && l.cleaning.Load() {
			return
		}
		log.Warn().
			Msgf("Exit watchdog fired after %.0fs, forcing process exit (a cleanup step or non-daemon thread is wedged).", after.Seconds())
		if kill != nil {
			kill()
		}
		status := 1
		if code != nil {
			status = code()
		}
		proc.Exit(status)
	})
}
