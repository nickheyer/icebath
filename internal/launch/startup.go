package launch

import (
	"cmp"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	launchconfig "github.com/lotekrelay/icebath/v2/internal/launch/config"
	"github.com/lotekrelay/icebath/v2/internal/profile/home"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

const (
	// RestartExit is the exit code indicating that the service manager should restart the process.
	RestartExit = 75
	// StartupStalled is the exit reason recorded when the startup watchdog terminates a stalled start.
	StartupStalled = "startup_watchdog"
)

// Environment variables read before config loads so stalls during config loading are covered.
const (
	startupVariable        = "ICEBATH_STARTUP_WATCHDOG"
	startupTimeoutVariable = "ICEBATH_STARTUP_WATCHDOG_TIMEOUT_S"
)

const (
	// startupDefault is the fallback startup timeout when no env var or setting provides a valid duration.
	startupDefault = 300 * time.Second
	// startupLeast is the minimum allowed startup timeout from env var or config.
	startupLeast = 30 * time.Second
	// pollSlice caps the sleep interval between deadline checks so kicks and leases take effect promptly.
	pollSlice = 5 * time.Second
	// cpuProgress is the minimum CPU seconds required per window to earn a deadline extension.
	cpuProgress = 1.0
	// maxExtensions caps CPU-based deadline extensions (longer operations must use a progress lease).
	maxExtensions = 3
	// leaseMost caps a single progress lease (long phases renew their lease to show liveness).
	leaseMost = 15 * time.Minute
	// markWait bounds the exit-record write in case a deadlocked goroutine holds the lock.
	markWait = 5 * time.Second
	// flushWait bounds flushing queued log records so a wedged logger cannot prevent exit.
	flushWait = 3 * time.Second
	// fireBound bounds the entire fire sequence so the escort exits even if forensics hang.
	fireBound = 10 * time.Second
	// dumpFile is the log filename for goroutine stack dumps when the watchdog fires.
	dumpFile = "startup-watchdog.log"
	// dumpMost is the byte size threshold for rotating dumpFile to .1 before appending.
	dumpMost = 4 << 20
)

// falsey lists case-insensitive values of ICEBATH_STARTUP_WATCHDOG that disable the watchdog.
var falsey = []string{"0", "false", "no", "off"}

// StartupDisabled reports whether ICEBATH_STARTUP_WATCHDOG is set to a falsey value (0, false, no, off).
func StartupDisabled() bool {
	return slices.Contains(falsey, strings.ToLower(strings.TrimSpace(os.Getenv(startupVariable))))
}

// StartupTimeout returns the startup timeout from ICEBATH_STARTUP_WATCHDOG_TIMEOUT_S in seconds, defaulting to 5m and clamping positive
// values to at least 30s.
func StartupTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv(startupTimeoutVariable))
	if raw == "" {
		return startupDefault
	}
	n, ok := decimal(raw)
	if !ok {
		log.Warn().Msgf("%s=%q is not a valid number of seconds, using default startup timeout of %.0fs.",
			startupTimeoutVariable, raw, startupDefault.Seconds())
		return startupDefault
	}
	if n <= 0 {
		return startupDefault
	}
	return max(span(n), startupLeast)
}

// bounded clamps a configured startup timeout to at least 30s, or 5m if zero or negative.
func bounded(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return startupDefault
	}
	return max(timeout, startupLeast)
}

// decimal parses a float string like Python float(), accepting infinities and underscores while rejecting hex and NaN.
func decimal(text string) (float64, bool) {
	digits := strings.TrimLeft(text, "+-")
	if len(digits) > 1 && digits[0] == '0' && (digits[1] == 'x' || digits[1] == 'X') {
		return 0, false
	}
	n, err := strconv.ParseFloat(text, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) || math.IsNaN(n) {
		return 0, false
	}
	return n, true
}

// span converts positive seconds to time.Duration, saturating at math.MaxInt64.
func span(seconds float64) time.Duration {
	if ns := seconds * float64(time.Second); ns < math.MaxInt64 {
		return time.Duration(ns)
	}
	return math.MaxInt64
}

// plus adds non-negative durations, saturating at math.MaxInt64.
func plus(a, b time.Duration) time.Duration {
	if sum := a + b; sum >= a {
		return sum
	}
	return math.MaxInt64
}

// later returns the later of a and b.
func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// Startup is the per-process startup watchdog. It monitors server startup until listening, dumping goroutine stacks and exiting with
// RestartExit on stall. Methods are safe on a nil or unarmed receiver.
type Startup struct {
	mu sync.Mutex
	// held is the active watch, or nil when disarmed.
	held *watch
	// logs is the dump directory, resolved lazily if empty.
	logs string
	// record writes the exit code and reason to the process record if non-nil.
	record func(code int, reason string)
	// flush spills queued log records before exit if non-nil.
	flush func()
	// off disables arming once configured off without an env override.
	off bool
	// stopped permanently disarms the watchdog when the process context ends.
	stopped bool
}

// NewStartup returns an unarmed startup watchdog.
func NewStartup() *Startup {
	return &Startup{}
}

type startupKey struct{}

// WithStartup attaches s to ctx and permanently disarms it when ctx is canceled.
func WithStartup(ctx context.Context, s *Startup) context.Context {
	if s != nil {
		context.AfterFunc(ctx, s.stop)
	}
	return context.WithValue(ctx, startupKey{}, s)
}

// StartupOf retrieves the startup watchdog from ctx, or returns nil if absent.
func StartupOf(ctx context.Context) *Startup {
	s, _ := ctx.Value(startupKey{}).(*Startup)
	return s
}

// Arm starts a watch with timeout (or StartupTimeout if <= 0) unless disabled or stopped, preserving any existing active watch.
func (s *Startup) Arm(timeout time.Duration) bool {
	if s == nil {
		return false
	}
	timeout = s.resolve(timeout)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.arm(timeout, nil)
}

// resolve computes the effective timeout outside s.mu so invalid env warnings log without holding the lock.
func (s *Startup) resolve(timeout time.Duration) time.Duration {
	if w := s.current(); timeout > 0 || w != nil && w.alive() {
		return timeout
	}
	return StartupTimeout()
}

// arm starts a new watch under s.mu, inheriting any progress lease from from.
func (s *Startup) arm(timeout time.Duration, from *watch) bool {
	if s.off || s.stopped || StartupDisabled() {
		return false
	}
	if s.held != nil && s.held.alive() {
		return true
	}
	if timeout <= 0 {
		timeout = StartupTimeout()
	}
	w := newWatch(timeout, RestartExit)
	if from != nil {
		w.inherit(from)
	}
	s.held = w
	go s.run(w)
	return true
}

// Disarm stops any active watch idempotently.
func (s *Startup) Disarm() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drop()
}

// drop disarms and returns the active watch under s.mu, or nil.
func (s *Startup) drop() *watch {
	w := s.held
	s.held = nil
	if w != nil {
		w.disarm()
	}
	return w
}

// stop permanently disables the watchdog when the process context ends.
func (s *Startup) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	s.drop()
}

// current returns the active watch under s.mu, or nil.
func (s *Startup) current() *watch {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held
}

// Kick resets the active watch deadline to now plus timeout plus extra (clamped >= 0). Callers entering intentional idle waits call Kick
// first.
func (s *Startup) Kick(extra time.Duration) {
	if w := s.current(); w != nil {
		w.kick(extra)
	}
}

// Lease grants a progress lease of up to 15 minutes for phase, extending expired deadlines without CPU progress. Non-positive durations are
// ignored and empty phase preserves the previous phase.
func (s *Startup) Lease(expected time.Duration, phase string) {
	if w := s.current(); w != nil {
		w.lease(expected, phase)
	}
}

// Logs sets the directory for startup-watchdog.log.
func (s *Startup) Logs(dir string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = dir
}

// Recording sets the callback used to record RestartExit and StartupStalled before exit.
func (s *Startup) Recording(record func(code int, reason string)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.record = record
}

// Flushing sets the callback used to flush queued log records before exit.
func (s *Startup) Flushing(flush func()) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flush = flush
}

// Configure applies config settings after loading, letting environment overrides take precedence and carrying over active progress leases.
func (s *Startup) Configure(cfg *config.Config) {
	if s == nil {
		return
	}
	_, told := os.LookupEnv(startupVariable)
	_, timed := os.LookupEnv(startupTimeoutVariable)
	off := !told && !cfg.GetBool(launchconfig.StartupWatchdog)
	timeout := bounded(cfg.GetDuration(launchconfig.StartupTimeout))
	if timed {
		timeout = s.resolve(0)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.off = s.off || off
	if s.off || StartupDisabled() {
		s.drop()
		return
	}
	var from *watch
	if !timed {
		from = s.drop()
	}
	s.arm(timeout, from)
}

// stage tracks the lifecycle of a watch so disarm and fire race safely under w.mu.
type stage int

const (
	stageArmed stage = iota
	stageDisarmed
	stageFiring
)

// outcome represents the result of a deadline expiration check.
type outcome int

const (
	// kept means the deadline was extended.
	kept outcome = iota
	// gone means the watch was disarmed.
	gone
	// fired means the watch claimed the fire transition.
	fired
)

// watch tracks one armed startup watchdog instance.
type watch struct {
	timeout time.Duration
	code    int
	// at records when the watch was armed.
	at time.Time

	mu         sync.Mutex
	stage      stage
	deadline   time.Time
	extensions int
	// leaseUntil is the expiration time of the active progress lease, or zero.
	leaseUntil time.Time
	// phase records the most recent phase that took a lease.
	phase string
	// leases counts total leases granted.
	leases int
	// flush spills queued log records before escort forces exit, set when fire starts.
	flush func()

	// stopped closes on disarm.
	stopped chan struct{}
	once    sync.Once
	// ended closes when the monitor goroutine exits.
	ended chan struct{}
	// done closes once forensics complete so the escort returns without forcing exit.
	done chan struct{}
}

func newWatch(timeout time.Duration, code int) *watch {
	now := time.Now()
	return &watch{timeout: timeout, code: code, at: now, deadline: now.Add(timeout), stopped: make(chan struct{}),
		ended: make(chan struct{}), done: make(chan struct{})}
}

// inherit copies lease state from an earlier watch so re-arming preserves active leases.
func (w *watch) inherit(from *watch) {
	from.mu.Lock()
	until, phase, leases := from.leaseUntil, from.phase, from.leases
	from.mu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.leaseUntil, w.phase, w.leases = until, phase, leases
}

// alive reports whether the monitor goroutine is still running.
func (w *watch) alive() bool {
	select {
	case <-w.ended:
		return false
	default:
		return true
	}
}

// disarm transitions an armed watch to disarmed and wakes the monitor goroutine.
func (w *watch) disarm() {
	w.mu.Lock()
	if w.stage == stageArmed {
		w.stage = stageDisarmed
	}
	w.mu.Unlock()
	w.once.Do(func() { close(w.stopped) })
}

// kick extends the deadline to now plus timeout plus extra (clamped >= 0).
func (w *watch) kick(extra time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deadline = time.Now().Add(plus(w.timeout, max(extra, 0)))
}

// lease extends leaseUntil to now plus min(expected, leaseMost) if later.
func (w *watch) lease(expected time.Duration, phase string) {
	if expected <= 0 {
		return
	}
	until := time.Now().Add(min(expected, leaseMost))
	w.mu.Lock()
	defer w.mu.Unlock()
	w.leaseUntil = later(w.leaseUntil, until)
	if phase != "" {
		w.phase = phase
	}
	w.leases++
}

// left returns time remaining until deadline and whether the watch is still armed.
func (w *watch) left(now time.Time) (time.Duration, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.deadline.Sub(now), w.stage == stageArmed
}

// expire evaluates whether an expired deadline is extended via active lease or CPU progress, or triggers firing.
func (w *watch) expire(now time.Time, cpu float64, last *float64) outcome {
	w.mu.Lock()
	if w.stage != stageArmed {
		w.mu.Unlock()
		return gone
	}
	if w.leaseUntil.After(now) {
		w.deadline = later(w.leaseUntil, now.Add(min(pollSlice, w.timeout)))
		until, phase := w.leaseUntil, cmp.Or(w.phase, "unknown")
		w.mu.Unlock()
		*last = cpu
		log.Warn().Msgf("Server startup exceeded %.0fs, but phase %s has a progress lease for %.0fs more, continuing to wait.",
			w.timeout.Seconds(), phase, until.Sub(now).Seconds())
		return kept
	}
	if cpu >= 0 && *last >= 0 && cpu-*last >= cpuProgress && w.extensions < maxExtensions {
		used := cpu - *last
		*last = cpu
		w.extensions++
		w.deadline = now.Add(w.timeout)
		extensions := w.extensions
		w.mu.Unlock()
		log.Warn().Msgf("Server startup exceeded %.0fs, using %.1fs of CPU in the last window, extending deadline (CPU extension %d of %d). "+
			"Long phases should take a progress lease instead.", w.timeout.Seconds(), used, extensions, maxExtensions)
		return kept
	}
	w.stage = stageFiring
	w.mu.Unlock()
	return fired
}

// extended returns the number of CPU extensions granted.
func (w *watch) extended() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.extensions
}

// record formats the JSON fire event with fixed key order matching Python json.dumps.
func (w *watch) record(now time.Time) []byte {
	w.mu.Lock()
	extensions, leases, phase := w.extensions, w.leases, w.phase
	w.mu.Unlock()
	var last any
	if phase != "" {
		last = phase
	}
	line, err := jsonx.Encode(jsonx.NewObject("ts", isoformat(now), "tag", "startup_watchdog.fired", "pid", os.Getpid(),
		"timeout_s", w.timeout.Seconds(), "elapsed_s", math.Round(now.Sub(w.at).Seconds()*1000)/1000, "extensions", extensions,
		"lease_count", leases, "last_lease_phase", last, "exit_code", w.code))
	if err != nil {
		return nil
	}
	return append(line, '\n')
}

// isoformat formats t in UTC matching Python datetime.isoformat.
func isoformat(t time.Time) string {
	t = t.UTC()
	if t.Nanosecond()/int(time.Microsecond) == 0 {
		return t.Format("2006-01-02T15:04:05-07:00")
	}
	return t.Format("2006-01-02T15:04:05.000000-07:00")
}

// run polls the watch until disarmed or fired.
func (s *Startup) run(w *watch) {
	defer close(w.ended)
	last := cpuSeconds()
	for {
		left, armed := w.left(time.Now())
		if !armed {
			return
		}
		if left > 0 {
			timer := time.NewTimer(min(left, pollSlice))
			select {
			case <-w.stopped:
				timer.Stop()
				return
			case <-timer.C:
			}
			continue
		}
		switch w.expire(time.Now(), cpuSeconds(), &last) {
		case gone:
			return
		case fired:
			s.fire(w)
			return
		}
	}
}

// cpuSeconds returns cumulative user and system CPU seconds for this process, or -1 if unavailable.
func cpuSeconds() float64 {
	return proc.ReadSelf().CPU()
}

// fire dumps goroutine stacks, records the exit, flushes queued logs, and terminates the process under an escort timer.
func (s *Startup) fire(w *watch) {
	s.mu.Lock()
	logs, record, flush := s.logs, s.record, s.flush
	s.mu.Unlock()
	w.mu.Lock()
	w.flush = flush
	w.mu.Unlock()
	go w.escort()
	if logs == "" {
		logs = homeLogs()
	}
	now := time.Now()
	where := "standard error"
	if logs != "" {
		where = filepath.Join(logs, dumpFile)
	}
	log.Error().Msgf("icebath server did not start serving within %.0fs (%.0fs elapsed, %d CPU extensions) with no active progress lease "+
		"or CPU progress, writing goroutine stacks to %s and exiting with code %d.", w.timeout.Seconds(), now.Sub(w.at).Seconds(),
		w.extended(), where, w.code)
	if logs != "" {
		dump(logs, w.record(now))
	}
	if err := pprof.Lookup("goroutine").WriteTo(os.Stderr, 2); err != nil {
		log.Debug().Err(err).Msg("Failed to write goroutine stacks to stderr.")
	}
	mark(record, w.code)
	spill(flush)
	close(w.done)
	proc.Exit(w.code)
}

// escort forces exit after fireBound if the fire path stalls.
func (w *watch) escort() {
	timer := time.NewTimer(fireBound)
	defer timer.Stop()
	select {
	case <-w.done:
	case <-timer.C:
		w.mu.Lock()
		flush := w.flush
		w.mu.Unlock()
		spill(flush)
		proc.Exit(w.code)
	}
}

// dump appends the fire record and goroutine stacks to startup-watchdog.log, rotating at dumpMost.
func dump(logs string, record []byte) {
	path := filepath.Join(logs, dumpFile)
	if err := os.MkdirAll(logs, 0o700); err != nil {
		log.Debug().Err(err).Str("path", path).Msg("Failed to create logs directory for watchdog dump.")
		return
	}
	if info, err := os.Stat(path); err == nil && info.Size() > dumpMost {
		if err := os.Rename(path, path+".1"); err != nil {
			log.Debug().Err(err).Str("path", path).Msg("Failed to rotate watchdog dump file.")
		}
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		log.Debug().Err(err).Str("path", path).Msg("Failed to open watchdog dump file.")
		return
	}
	defer f.Close()
	if _, err := f.Write(record); err != nil {
		log.Debug().Err(err).Str("path", path).Msg("Failed to write watchdog dump record.")
	}
	if err := pprof.Lookup("goroutine").WriteTo(f, 2); err != nil {
		log.Debug().Err(err).Str("path", path).Msg("Failed to write watchdog goroutine stacks.")
	}
}

// mark invokes record with RestartExit and StartupStalled under a markWait timeout, recovering from panics.
func mark(record func(code int, reason string), code int) {
	if record == nil {
		return
	}
	marked := make(chan struct{})
	go func() {
		defer close(marked)
		defer func() { recover() }()
		record(code, StartupStalled)
	}()
	timer := time.NewTimer(markWait)
	defer timer.Stop()
	select {
	case <-marked:
	case <-timer.C:
	}
}

// spill invokes flush under flushWait, recovering from panics so a wedged logger cannot block exit.
func spill(flush func()) {
	if flush == nil {
		return
	}
	flushed := make(chan struct{})
	go func() {
		defer close(flushed)
		defer func() { recover() }()
		flush()
	}()
	timer := time.NewTimer(flushWait)
	defer timer.Stop()
	select {
	case <-flushed:
	case <-timer.C:
	}
}

// homeLogs resolves the default logs directory before main sets the configured directory.
func homeLogs() string {
	user, _ := os.UserHomeDir()
	configured, _ := os.UserConfigDir()
	cwd, _ := os.Getwd()
	h, err := home.Resolve(home.Facts{Getenv: os.Getenv, User: user, Config: configured, Cwd: cwd, Windows: runtime.GOOS == "windows",
		UID: os.Geteuid(), OwnerUID: -1, OwnerGID: -1})
	if err != nil || h.Root == "" {
		return ""
	}
	return filepath.Join(h.Root, "logs")
}
