package terminal

import (
	"context"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// How often a running command's wait logs that it is still alive.
const waitHeartbeat = 30 * time.Second

// waitTrace logs the life of one command wait at debug level: entry, interrupt or timeout detection, a heartbeat every 30 seconds and
// the exit, so a report that the agent never saw an interrupt can be diagnosed from the log. It costs nothing unless debug logging is on.
type waitTrace struct {
	on        bool
	pid       int
	timeout   time.Duration
	start     time.Time
	beat      time.Time
	wakes     int
	cancelled func() bool
}

// newWaitTrace starts a trace for the wait on p.
func newWaitTrace(ctx context.Context, p Proc, timeout time.Duration) *waitTrace {
	t := &waitTrace{on: log.Logger.GetLevel() <= zerolog.DebugLevel && zerolog.GlobalLevel() <= zerolog.DebugLevel}
	if !t.on {
		return t
	}
	t.pid, t.timeout, t.start = p.Pid(), timeout, time.Now()
	t.beat = t.start
	t.cancelled = func() bool { return ctx.Err() != nil }
	return t
}

func (t *waitTrace) event(name string) *zerolog.Event {
	return log.Debug().Str("event", name).Int("pid", t.pid).Int("wakes", t.wakes).Dur("elapsed", time.Since(t.start))
}

func (t *waitTrace) enter() {
	if t.on {
		t.event("enter").Dur("timeout", t.timeout).Bool("interrupted", t.cancelled()).Msg("Command wait started")
	}
}

func (t *waitTrace) woke() {
	if !t.on {
		return
	}
	t.wakes++
	if time.Since(t.beat) < waitHeartbeat {
		return
	}
	t.beat = time.Now()
	t.event("heartbeat").Bool("interrupted", t.cancelled()).Msg("Command wait is alive")
}

func (t *waitTrace) interrupted() {
	if t.on {
		t.event("interrupt").Msg("Command wait saw an interrupt, so the process group is being killed")
	}
}

func (t *waitTrace) timedOut() {
	if t.on {
		t.event("timeout").Dur("timeout", t.timeout).Msg("Command wait reached its timeout")
	}
}

func (t *waitTrace) exited(code int) {
	if t.on {
		t.event("exit").Int("code", code).Msg("Command exited")
	}
}
