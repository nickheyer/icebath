package diagnostics

import (
	"context"
	"os"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// launchdStopReserve is the part of launchd's exit timeout a signal-driven stop keeps for the teardown after the run drain: stopping
	// runs, closing the chat apps and the stores.
	launchdStopReserve = 10 * time.Second
	// launchdDumpMargin is how long before launchd's kill the shutdown watchdog fires, so its dump and exit record land first.
	launchdDumpMargin = 2 * time.Second
	// launchdAsk bounds reading the exit timeout from launchctl.
	launchdAsk = 5 * time.Second
)

// exitTimed reads launchd's live exit timeout for this process's job once, in the background. launchd kills a job at its live timeout,
// which the per-user domain clamps to 60 seconds whatever the property list says, so a stop a signal began has to fit inside it. A
// timeout that cannot be read leaves the configured budgets as they are.
func (d *Diagnostics) exitTimed() {
	d.spawn(func(ctx context.Context) {
		timeout, ok := exitTimeout(ctx)
		if !ok {
			return
		}
		d.mu.Lock()
		d.launchd = timeout
		d.mu.Unlock()
		log.Debug().Str("exit_timeout", strs.Rounded(timeout)).Msg("launchd ends a stop of this server after its exit timeout")
	})
}

// launchdTimed returns launchd's live exit timeout when the stop in progress began with a signal, which is how launchd stops a job and
// what it times. It returns zero when another cause began the stop, before a stop began, until Activate read the timeout, and when
// launchd does not run this process.
func (d *Diagnostics) launchdTimed() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.launchd <= 0 || d.watchdog == nil || !d.watchdog.signaled {
		return 0
	}
	return d.launchd
}

// StopBudget returns the run drain the stop in progress may use: drain itself, except that under launchd a stop a signal began keeps
// launchdStopReserve of the live exit timeout for the teardown after the drain. It never lengthens the drain.
func (d *Diagnostics) StopBudget(drain time.Duration) time.Duration {
	if timeout := d.launchdTimed(); timeout > 0 {
		return min(drain, max(timeout-launchdStopReserve, 0))
	}
	return drain
}

// Signaled returns the stop signal a stop cause from signal.NotifyContext names, false for any other cause.
func Signaled(cause error) (os.Signal, bool) {
	return signalOf(cause)
}
