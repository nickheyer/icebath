package diagnostics

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"

	diagnosticsconfig "github.com/lotekrelay/icebath/v2/internal/diagnostics/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	runnerconfig "github.com/lotekrelay/icebath/v2/internal/runner/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// ReasonShutdown is the exit reason recorded when the shutdown watchdog ends a stop that hung.
const ReasonShutdown = "shutdown_watchdog"

const (
	// Default exit code when the shutdown watchdog forces exit without a specific stop code
	shutdownExit = 1
	// Files in the logs folder for shutdown contexts with process listings, and for watchdog dumps, each moved to a .1 file before an
	// append once it passes its size so forensics never grow without bound
	shutdownLog     = "shutdown.log"
	shutdownLogMost = 1 << 20
	watchdogLog     = "shutdown-watchdog.log"
	watchdogLogMost = 4 << 20
	// Bound on the process listing taken when a stop begins
	listingTimeout = 5 * time.Second
	// Bound on the memory sample taken when a watchdog fires, so a stalled procfs read still leaves time for the dump
	sampleBound = 2 * time.Second
	// Bound on the whole fire sequence; past it the process exits without the rest of its forensics
	fireBound = 10 * time.Second
	// Time added after fireBound so a later backstop never races the watchdog's own exit
	backstopMargin = time.Second
	// Goroutines written to standard error when a watchdog fires; the file copy keeps them all, while the copy a supervisor's journal
	// keeps grows with this cap rather than with how many goroutines the process runs
	stderrGoroutines = 100
	// Largest goroutine dump taken, the same bound pprof uses
	stacksMost = 64 << 20
)

// Summary is the identity of one process: never its command line, whose bytes can hold tokens and addresses.
type Summary struct {
	PID   int    `json:"pid"`
	Name  string `json:"name,omitempty"`
	State string `json:"state,omitempty"`
	PPID  int    `json:"ppid,omitempty"`
	UID   string `json:"uid,omitempty"`
}

// Context is a snapshot of who or what asked this process to stop, taken without blocking as the stop begins.
type Context struct {
	At           time.Time `json:"ts"`
	Signal       string    `json:"signal"`
	SignalNumber int       `json:"signal_num,omitempty"`
	// Cause text when the stop came from something other than a signal
	Cause      string   `json:"cause,omitempty"`
	PID        int      `json:"pid"`
	PPID       int      `json:"ppid"`
	Parent     Summary  `json:"parent"`
	Self       Summary  `json:"self"`
	Invocation string   `json:"systemd_invocation_id,omitempty"`
	Journal    string   `json:"systemd_journal_stream,omitempty"`
	Systemd    bool     `json:"under_systemd"`
	Supervisor string   `json:"supervisor"`
	Load       *float64 `json:"loadavg_1m,omitempty"`
	// A debugger or tracer attached to this process, when one is
	Tracer        int      `json:"tracer_pid,omitempty"`
	TracerSummary *Summary `json:"tracer,omitempty"`
}

// Snapshot captures who or what asked this process to stop. cause is the cause of the canceled stop context, whose text names the signal
// for a signal.NotifyContext. It never blocks and never fails.
func Snapshot(cause error) Context {
	pid, ppid := os.Getpid(), os.Getppid()
	c := Context{At: time.Now(), Signal: "none", PID: pid, PPID: ppid, Parent: summary(ppid), Self: summary(pid),
		Invocation: os.Getenv("INVOCATION_ID"), Journal: os.Getenv("JOURNAL_STREAM"), Load: loadavg()}
	if sig, ok := signalOf(cause); ok {
		c.Signal = signalName(sig)
		if number, ok := sig.(syscall.Signal); ok {
			c.SignalNumber = int(number)
		}
	} else if cause != nil {
		c.Cause = cause.Error()
	}
	// Supervision is read from what the supervisor stamps, never from the parent being PID 1: every orphan is reparented to PID 1.
	c.Systemd = c.Invocation != ""
	c.Supervisor = "none"
	if kind := install.Supervised().Kind; kind != "" {
		c.Supervisor = kind
	}
	if tracer := tracerOf(pid); tracer > 0 {
		c.Tracer = tracer
		s := summary(tracer)
		c.TracerSummary = &s
	}
	return c
}

// signalOf returns the stop signal named in a signal.NotifyContext cause, whose error type is not exported: its text is all it offers.
func signalOf(cause error) (os.Signal, bool) {
	if cause == nil {
		return nil, false
	}
	for _, sig := range stopSignals {
		if cause.Error() == sig.String()+" signal received" {
			return sig, true
		}
	}
	return nil, false
}

// signalName returns the conventional SIG name of sig.
func signalName(sig os.Signal) string {
	if name, ok := knownSignal(sig); ok {
		return name
	}
	if number, ok := sig.(syscall.Signal); ok {
		return "signal#" + strconv.Itoa(int(number))
	}
	return sig.String()
}

// Line renders c as one scannable log line: the parent's identity, never its command line.
func (c Context) Line() string {
	load := "?"
	if c.Load != nil {
		load = strconv.FormatFloat(*c.Load, 'f', 2, 64)
	}
	parent := "?"
	if c.Parent.Name != "" {
		parent = c.Parent.Name
	}
	systemd := "no"
	if c.Systemd {
		systemd = "yes"
	}
	line := fmt.Sprintf("signal=%s under_systemd=%s supervisor=%s parent_pid=%d parent_name=%s loadavg_1m=%s", c.Signal, systemd,
		c.Supervisor, c.PPID, parent, load)
	if c.Tracer > 0 {
		line += " tracer_pid=" + strconv.Itoa(c.Tracer)
	}
	return line
}

// JSON renders c for structured ingestion, or "{}" if it cannot be encoded.
func (c Context) JSON() string {
	data, err := json.Marshal(c)
	if err != nil {
		return "{}"
	}
	return string(data)
}

// logsFolder returns the logs folder inside the settings folder.
func (d *Diagnostics) logsFolder() string {
	return filepath.Join(d.config.Dir(), "logs")
}

// Leash returns how long a stop may take before the shutdown watchdog ends it: the run drain plus the configured grace, at most launchd's
// live exit timeout less launchdDumpMargin for a stop a signal began under launchd, or 0 when the watchdog is off.
func (d *Diagnostics) Leash() time.Duration {
	grace := d.config.GetDuration(diagnosticsconfig.ShutdownGrace)
	if grace <= 0 {
		return 0
	}
	leash := max(d.config.GetDuration(runnerconfig.Drain), 0) + grace
	// launchd kills a stop a signal began at its live exit timeout, so the watchdog fires before that, while its dump can still land.
	if timeout := d.launchdTimed(); timeout > 0 {
		leash = min(leash, max(timeout-launchdDumpMargin, 0))
	}
	return leash
}

// LeashLeft returns how long the stop in progress may still take before the shutdown watchdog ends it, false when no stop began yet or
// the watchdog is off.
func (d *Diagnostics) LeashLeft() (time.Duration, bool) {
	leash := d.Leash()
	d.mu.Lock()
	w := d.watchdog
	d.mu.Unlock()
	if w == nil || leash <= 0 {
		return 0, false
	}
	return max(leash-time.Since(w.began), 0), true
}

// Backstop returns how long after a stop begins the shutdown watchdog has ended the process at the latest: its leash, the bound on its
// forensics, and a margin. Another exit timer armed when the stop begins waits at least this long, so it never cuts the watchdog's dump
// and exit record short. It is 0 when the watchdog is off.
func (d *Diagnostics) Backstop() time.Duration {
	leash := d.Leash()
	if leash <= 0 {
		return 0
	}
	return leash + fireBound + backstopMargin
}

// exitProcess terminates the process with status (overridden in tests).
var exitProcess = proc.Exit

// runListing appends a process listing during shutdown (overridden in tests).
var runListing = listing

// ExitStatus returns the exit code the shutdown watchdog would use to end a wedged stop.
func (d *Diagnostics) ExitStatus() int {
	d.mu.Lock()
	w := d.watchdog
	exits := d.exits
	d.mu.Unlock()
	if w != nil {
		return w.status()
	}
	return (&watchdog{exits: exits}).status()
}

// Exits registers a callback returning the intended shutdown exit code (0 for default). When the shutdown watchdog
// forces exit on a hung shutdown, it preserves non-zero codes like held or restart for service managers.
func (d *Diagnostics) Exits(code func() int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.exits = code
}

// Stopping records who asked this process to stop, starts a bounded process listing, stands the liveness watchdog down, and arms the
// shutdown watchdog so a stop that hangs cannot hang forever. cause is context.Cause of the canceled stop context, and kill ends child
// commands and flushes logs before a forced exit. Call the returned disarm only once teardown ran to completion: a teardown that panicked
// or hung leaves the watchdog armed to force the exit on its leash. Later calls return the same disarm, and disarm may be called more
// than once.
func (d *Diagnostics) Stopping(cause error, kill func()) (disarm func()) {
	d.mu.Lock()
	if w := d.watchdog; w != nil {
		d.mu.Unlock()
		return w.disarm
	}
	_, signaled := signalOf(cause)
	w := &watchdog{done: make(chan struct{}), signaled: signaled, began: time.Now(), exits: d.exits}
	d.watchdog = w
	d.mu.Unlock()
	d.standDown()
	snapshot := Snapshot(cause)
	log.Info().Str("context", snapshot.Line()).Msg("Shutdown requested")
	folder := d.logsFolder()
	if err := os.MkdirAll(folder, 0o700); err == nil {
		path := filepath.Join(folder, shutdownLog)
		if f, err := appendTo(path, shutdownLogMost); err == nil {
			fmt.Fprintln(f, snapshot.JSON())
			f.Close()
			go runListing(path, snapshot.Signal)
		}
	}
	if leash := d.Leash(); leash > 0 {
		w.mu.Lock()
		if !w.stopped {
			w.timer = time.AfterFunc(leash, func() { d.fire(w, leash, snapshot, kill) })
		}
		w.mu.Unlock()
	}
	return w.disarm
}

// watchdog is the shutdown watchdog armed by Stopping.
type watchdog struct {
	mu      sync.Mutex
	timer   *time.Timer
	stopped bool
	done    chan struct{}
	// signaled is set when a signal began the stop, which launchd times with the exit timeout of its job
	signaled bool
	// began is when the stop began and the watchdog was armed
	began time.Time
	// exits snapshots the Exits callback at arm time so a firing watchdog never blocks on a locked mutex during a hung stop
	exits func() int
}

// status returns the shutdown exit code for a watchdog-forced exit: the registered non-zero code (such as held or restart)
// if set, or shutdownExit otherwise.
func (w *watchdog) status() int {
	if w.exits != nil {
		if code := w.exits(); code != 0 {
			return code
		}
	}
	return shutdownExit
}

// disarm stops the watchdog once teardown finished.
func (w *watchdog) disarm() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return
	}
	w.stopped = true
	close(w.done)
	if w.timer != nil {
		w.timer.Stop()
	}
}

// appendTo opens path for appending, first moving a file past most bytes to path.1.
func appendTo(path string, most int64) (*os.File, error) {
	if info, err := os.Stat(path); err == nil && info.Size() > most {
		if err := os.Rename(path, path+".1"); err != nil {
			log.Debug().Err(err).Str("path", path).Msg("Failed to rotate a diagnostics log")
		}
	}
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
}

// listing appends a process listing (identity and resource columns only, never command lines) to path. The listing runs in its own
// session or process group with a sanitized environment, so a supervisor that kills this process group still lets it finish and no
// secret reaches it, and it is bounded by listingTimeout even when this process exits before it does.
func listing(path, signal string) {
	ctx, cancel := context.WithTimeout(context.Background(), listingTimeout)
	defer cancel()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	cmd := listCommand(ctx, signal, os.Getpid())
	cmd.Stdout, cmd.Stderr, cmd.Stdin = f, f, nil
	detach(cmd)
	if err := cmd.Run(); err != nil {
		log.Debug().Err(err).Msg("Shutdown process listing did not finish")
	}
}

// bounded returns argv prefixed with the timeout program when one is installed, so a listing that outlives this process still ends on
// its own; without it the listing runs unbounded once this process is gone rather than being skipped.
func bounded(argv ...string) []string {
	for _, name := range []string{"timeout", "gtimeout"} {
		if found, err := exec.LookPath(name); err == nil {
			return append([]string{found, strconv.Itoa(int(listingTimeout / time.Second))}, argv...)
		}
	}
	return argv
}

// fired is the forensic record a watchdog writes before it ends the process.
type fired struct {
	Event string  `json:"event"`
	PID   int     `json:"pid"`
	Delay float64 `json:"delay_s"`
	At    string  `json:"fired_at"`
	// Who asked to stop and when the stop began, for the shutdown watchdog
	Context *Context  `json:"context,omitempty"`
	Started time.Time `json:"stop_began,omitzero"`
	// The run drain and the grace the leash is made of, for the shutdown watchdog
	Drain float64 `json:"drain_timeout_s,omitempty"`
	Grace float64 `json:"grace_s,omitempty"`
	// Missed checks in a row and the check interval, for the liveness watchdog
	Strikes int     `json:"strikes,omitempty"`
	Every   float64 `json:"probe_interval_s,omitempty"`
	// Host memory sampled as the watchdog fired, nil when the sample did not finish within sampleBound
	Memory   *Memory `json:"memory,omitempty"`
	Pressure string  `json:"host_memory_pressure,omitempty"`
}

// fire records forensics and ends a stop that outlived its leash: a memory sample, a dump of every goroutine to the logs folder and to
// standard error, the exit reason in the process record, child commands ended, and the process record released, all bounded by fireBound.
func (d *Diagnostics) fire(w *watchdog, leash time.Duration, snapshot Context, kill func()) {
	select {
	case <-w.done:
		return
	default:
	}
	status := w.status()
	escort := time.AfterFunc(fireBound, func() { exitProcess(status) })
	defer escort.Stop()
	record := fired{Event: "shutdown_watchdog_fired", PID: os.Getpid(), Delay: leash.Seconds(), At: isoformat(time.Now()),
		Context: &snapshot, Started: snapshot.At, Drain: max(d.config.GetDuration(runnerconfig.Drain), 0).Seconds(),
		Grace: d.config.GetDuration(diagnosticsconfig.ShutdownGrace).Seconds()}
	if m, ok := d.sampled(); ok {
		record.Memory, record.Pressure = &m, m.Pressure
	}
	path := d.dumped(record)
	log.Error().Str("dump", path).Msgf("Shutdown watchdog fired after %.0fs, forcing process exit because a shutdown step is wedged.",
		leash.Seconds())
	if kill != nil {
		kill()
	}
	d.Exiting(status, ReasonShutdown)
	d.release()
	exitProcess(status)
}

// sampled returns a host memory readout, or false when it did not finish within sampleBound.
func (d *Diagnostics) sampled() (Memory, bool) {
	sample := make(chan Memory, 1)
	go func() { sample <- d.Memory() }()
	timer := time.NewTimer(sampleBound)
	defer timer.Stop()
	select {
	case m := <-sample:
		return m, true
	case <-timer.C:
		return Memory{}, false
	}
}

// dumped writes record and every goroutine's stack to the watchdog log, then the record's event and at most stderrGoroutines stacks to
// standard error, which a supervisor's journal keeps even when the disk is wedged. It returns the watchdog log's path.
func (d *Diagnostics) dumped(record fired) string {
	header, _ := json.Marshal(record)
	stacks := allStacks()
	path := filepath.Join(d.logsFolder(), watchdogLog)
	if os.MkdirAll(d.logsFolder(), 0o700) == nil {
		if f, err := appendTo(path, watchdogLogMost); err == nil {
			f.Write(append(header, '\n'))
			fmt.Fprintln(f, "--- goroutine dump ---")
			f.Write(stacks)
			fmt.Fprintln(f, "--- end dump ---")
			f.Close()
		}
	}
	fmt.Fprintf(os.Stderr, "icebath %s after %.0fs (pid %d); dumping goroutine stacks.\n", strings.ReplaceAll(record.Event, "_", " "),
		record.Delay, record.PID)
	os.Stderr.Write(firstStacks(stacks, stderrGoroutines))
	return path
}

// allStacks returns the stacks of every goroutine, growing its buffer up to stacksMost.
func allStacks() []byte {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) || len(buf) >= stacksMost {
			return buf[:n]
		}
		buf = make([]byte, min(2*len(buf), stacksMost))
	}
}

// firstStacks returns the first most goroutines of a goroutine dump, with a line counting those left out.
func firstStacks(stacks []byte, most int) []byte {
	blocks := bytes.Split(bytes.TrimRight(stacks, "\n"), []byte("\n\n"))
	if len(blocks) <= most {
		return append(bytes.Join(blocks, []byte("\n\n")), '\n')
	}
	out := bytes.Join(blocks[:most], []byte("\n\n"))
	return fmt.Appendf(out, "\n\n(%d more goroutines not shown; the watchdog log has them all)\n", len(blocks)-most)
}

// release closes the process record and its lock so the next start finds the recorded exit rather than an unclean death.
func (d *Diagnostics) release() {
	d.mu.Lock()
	self := d.self
	d.mu.Unlock()
	if err := self.Close(); err != nil {
		log.Debug().Err(err).Msg("Failed to release the process record before the forced exit")
	}
}
