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

	"github.com/nickheyer/icebath/v2/internal/config"
	launchconfig "github.com/nickheyer/icebath/v2/internal/launch/config"
	"github.com/nickheyer/icebath/v2/internal/profile/home"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

const (
	// RestartExit is the exit code that asks the service manager to start the process again
	RestartExit = 75
	// StartupStalled is the exit reason that the startup watchdog records for the process it ends
	StartupStalled = "startup_watchdog"
)

// The variables that control the startup watchdog. The watchdog reads them itself before the settings load, because a stall while the
// settings load is in its scope
const (
	startupVariable        = "ICEBATH_STARTUP_WATCHDOG"
	startupTimeoutVariable = "ICEBATH_STARTUP_WATCHDOG_TIMEOUT_S"
)

const (
	// startupDefault is the startup timeout when no variable and no setting gives a usable timeout
	startupDefault = 300 * time.Second
	// startupLeast is the floor for a startup timeout from a variable or a setting
	startupLeast = 30 * time.Second
	// pollSlice caps the wait between two deadline checks, so a kick or an extension takes effect without busy waiting
	pollSlice = 5 * time.Second
	// cpuProgress is the processor time, in seconds, that one expired window must add to count as progress. A parked deadlock adds
	// microseconds, and a long schema step adds far more even on a slow disk
	cpuProgress = 1.0
	// maxExtensions caps the deadline extensions that processor progress earns. Processor time is evidence for the whole process, so a busy
	// goroutine elsewhere stretches a parked start to four timeouts at most. Longer work takes a progress lease
	maxExtensions = 3
	// leaseMost caps one progress lease. A phase that needs longer renews its lease, and each renewal proves that the phase still works
	leaseMost = 15 * time.Minute
	// markWait bounds the exit record, because a wedged goroutine may hold the lock that the record needs
	markWait = 5 * time.Second
	// fireBound bounds the whole fire path. The escort ends the process after fireBound even when a forensic step hangs
	fireBound = 10 * time.Second
	// dumpFile is the file in the logs folder that receives the record and every goroutine stack each time the watchdog fires
	dumpFile = "startup-watchdog.log"
	// dumpMost is the size in bytes past which the dump file moves to startup-watchdog.log.1 before the next fire appends
	dumpMost = 4 << 20
)

// falsey lists the values of ICEBATH_STARTUP_WATCHDOG that turn the watchdog off, after spaces are trimmed and letters lowered
var falsey = []string{"0", "false", "no", "off"}

// StartupDisabled reports whether ICEBATH_STARTUP_WATCHDOG turns the startup watchdog off: 0, false, no or off in any case, with spaces
// around the value ignored. Any other value leaves the watchdog on, and so does an empty value
func StartupDisabled() bool {
	return slices.Contains(falsey, strings.ToLower(strings.TrimSpace(os.Getenv(startupVariable))))
}

// StartupTimeout returns the startup timeout that ICEBATH_STARTUP_WATCHDOG_TIMEOUT_S sets in seconds. A missing or blank variable, a value
// of zero or less and text that is not a number all give 5 minutes, and the text that is not a number is logged. A value under 30 seconds
// gives 30 seconds
func StartupTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv(startupTimeoutVariable))
	if raw == "" {
		return startupDefault
	}
	n, ok := decimal(raw)
	if !ok {
		log.Warn().Msgf("%s is %q, which is not a number of seconds, so the startup watchdog uses the default timeout of %.0f seconds.",
			startupTimeoutVariable, raw, startupDefault.Seconds())
		return startupDefault
	}
	if n <= 0 {
		return startupDefault
	}
	return max(span(n), startupLeast)
}

// bounded applies the variable rule to a startup timeout from the settings: 5 minutes when the timeout is zero or less, otherwise at least
// 30 seconds
func bounded(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return startupDefault
	}
	return max(timeout, startupLeast)
}

// decimal reads text as a number the way Python's float reads it: decimal digits with an optional sign, point and exponent, underscores
// between digits, or an infinity. A number too large for a float64 reads as an infinity. A hexadecimal number and NaN are refused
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

// span converts a positive number of seconds to a duration and saturates at math.MaxInt64 nanoseconds
func span(seconds float64) time.Duration {
	if ns := seconds * float64(time.Second); ns < math.MaxInt64 {
		return time.Duration(ns)
	}
	return math.MaxInt64
}

// plus adds two durations that are zero or more and saturates at math.MaxInt64 nanoseconds
func plus(a, b time.Duration) time.Duration {
	if sum := a + b; sum >= a {
		return sum
	}
	return math.MaxInt64
}

// later returns the later time of a and b
func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// Startup is the startup watchdog for one process. main.go arms it at process entry for icebath server, before the settings load, and the
// server disarms it once it listens. A start that passes its deadline with no progress lease and no processor progress writes every
// goroutine stack to startup-watchdog.log and exits with RestartExit, so the service manager starts the server again. Every method is
// safe on a nil Startup and on a Startup that is not armed
type Startup struct {
	mu sync.Mutex
	// held is the armed watch, or nil while the watchdog is not armed
	held *watch
	// logs is the folder that receives the dump when the watchdog fires. While it is empty, the fire path resolves the folder itself
	logs string
	// record writes the exit code and reason into the process record, or is nil until the kernel passes it
	record func(code int, reason string)
	// off is set when the settings turn the watchdog off and no variable decides it
	off bool
	// stopped is set once the process context ends. The exit watchdog then governs the process, and this watchdog never arms again
	stopped bool
}

// NewStartup returns a startup watchdog that is not armed
func NewStartup() *Startup {
	return &Startup{}
}

type startupKey struct{}

// WithStartup returns a context that carries the startup watchdog. When ctx ends, the watchdog disarms and never arms again, because the
// exit watchdog governs a stopping process
func WithStartup(ctx context.Context, s *Startup) context.Context {
	if s != nil {
		context.AfterFunc(ctx, s.stop)
	}
	return context.WithValue(ctx, startupKey{}, s)
}

// StartupOf returns the startup watchdog that the context carries, or nil when the context has no watchdog. Every method is safe on nil,
// so a phase takes a lease without a check
func StartupOf(ctx context.Context) *Startup {
	s, _ := ctx.Value(startupKey{}).(*Startup)
	return s
}

// Arm arms the watchdog with the timeout, or with StartupTimeout when the timeout is zero or less. An explicit timeout has no floor. Arm
// returns true when a watch is armed after the call, and a watch that is already armed stays unchanged. It returns false when
// ICEBATH_STARTUP_WATCHDOG or the settings turn the watchdog off, and after the process context ended
func (s *Startup) Arm(timeout time.Duration) bool {
	if s == nil {
		return false
	}
	timeout = s.resolve(timeout)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.arm(timeout, nil)
}

// resolve returns the timeout, or StartupTimeout when the timeout is zero or less and no watch is armed. It runs before s.mu is taken, so
// the warning about a bad variable is logged outside the lock. Only a watch that ends between resolve and arm leaves arm to read the
// variable under the lock
func (s *Startup) resolve(timeout time.Duration) time.Duration {
	if w := s.current(); timeout > 0 || w != nil && w.alive() {
		return timeout
	}
	return StartupTimeout()
}

// arm arms a watch while s.mu is held. A watch from an earlier arm passes its progress lease on to the new watch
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

// Disarm turns the watchdog off once the server listens. It is idempotent, and a later Arm starts a fresh watch
func (s *Startup) Disarm() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drop()
}

// drop disarms the armed watch while s.mu is held and returns that watch, or nil when no watch was armed
func (s *Startup) drop() *watch {
	w := s.held
	s.held = nil
	if w != nil {
		w.disarm()
	}
	return w
}

// stop disarms the watchdog for good once the process context ends
func (s *Startup) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	s.drop()
}

// current returns the armed watch, or nil while the watchdog is not armed
func (s *Startup) current() *watch {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held
}

// Kick moves the armed watch's deadline to now plus the timeout plus extra, and counts a negative extra as zero. A caller that is about to
// wait on purpose with almost no processor use, such as the restart loop backoff, kicks first, so the wait does not look like a parked
// deadlock. Kick does nothing while the watchdog is not armed
func (s *Startup) Kick(extra time.Duration) {
	if w := s.current(); w != nil {
		w.kick(extra)
	}
}

// Lease takes a progress lease for the phase, which expects up to expected more time of long work, such as a schema step or a database
// repair. While a lease is current, an expired deadline moves to the lease end instead of firing, even with no processor progress. One
// lease is capped at 15 minutes, so a longer phase renews its lease, and a later lease never shortens an earlier lease. A duration of zero
// or less is ignored, and an empty phase keeps the phase of the earlier lease. Lease does nothing while the watchdog is not armed
func (s *Startup) Lease(expected time.Duration, phase string) {
	if w := s.current(); w != nil {
		w.lease(expected, phase)
	}
}

// Logs sets the folder that receives startup-watchdog.log when the watchdog fires. main.go sets it once it resolved the settings folder
func (s *Startup) Logs(dir string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = dir
}

// Recording passes the function that writes the exit code and reason into this process's record. The fire path calls it with RestartExit
// and StartupStalled on a separate goroutine and waits 5 seconds at most for it to return
func (s *Startup) Recording(record func(code int, reason string)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.record = record
}

// Configure applies the startup watchdog settings once they loaded, and a variable wins over its setting. When ICEBATH_STARTUP_WATCHDOG
// is missing and the Startup watchdog setting is off, the watchdog disarms and never arms again. When ICEBATH_STARTUP_WATCHDOG_TIMEOUT_S
// is missing, the watchdog arms again with the Startup timeout setting under the variable rule, so the deadline counts from now, and a
// current progress lease carries over. When the timeout variable is set, an armed watch stays unchanged, and a watchdog that is not armed
// arms with the timeout that the variable sets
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

// stage is where a watch is: armed, then disarmed or firing. A disarm and a fire both leave armed under the watch lock, so only one of them
// ever wins
type stage int

const (
	stageArmed stage = iota
	stageDisarmed
	stageFiring
)

// outcome is what a watch does once its deadline passed
type outcome int

const (
	// kept means that the deadline moved and the watch waits again
	kept outcome = iota
	// gone means that the watch is no longer armed
	gone
	// fired means that the watch claimed the fire transition
	fired
)

// watch is one armed startup watchdog: its deadline, its progress lease, its processor extensions and the goroutine that waits on them
type watch struct {
	timeout time.Duration
	code    int
	// at is when the watch was armed
	at time.Time

	mu         sync.Mutex
	stage      stage
	deadline   time.Time
	extensions int
	// leaseUntil is the end of the current progress lease, or the zero time before the first lease
	leaseUntil time.Time
	// phase is the phase that took the last progress lease with a name
	phase string
	// leases counts the progress leases taken
	leases int

	// stopped closes when the watch is disarmed
	stopped chan struct{}
	once    sync.Once
	// ended closes when the waiting goroutine returns
	ended chan struct{}
	// done closes when the fire path finished its forensics, so the escort ends without exiting
	done chan struct{}
}

func newWatch(timeout time.Duration, code int) *watch {
	now := time.Now()
	return &watch{timeout: timeout, code: code, at: now, deadline: now.Add(timeout), stopped: make(chan struct{}),
		ended: make(chan struct{}), done: make(chan struct{})}
}

// inherit copies an earlier watch's progress lease, so a lease that a phase took before the watchdog armed again keeps protecting that
// phase
func (w *watch) inherit(from *watch) {
	from.mu.Lock()
	until, phase, leases := from.leaseUntil, from.phase, from.leases
	from.mu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.leaseUntil, w.phase, w.leases = until, phase, leases
}

// alive reports whether the waiting goroutine still runs
func (w *watch) alive() bool {
	select {
	case <-w.ended:
		return false
	default:
		return true
	}
}

// disarm moves an armed watch to disarmed and wakes the waiting goroutine, which then returns. A watch that is firing keeps firing
func (w *watch) disarm() {
	w.mu.Lock()
	if w.stage == stageArmed {
		w.stage = stageDisarmed
	}
	w.mu.Unlock()
	w.once.Do(func() { close(w.stopped) })
}

// kick moves the deadline to now plus the timeout plus extra, with a negative extra counted as zero
func (w *watch) kick(extra time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deadline = time.Now().Add(plus(w.timeout, max(extra, 0)))
}

// lease moves the lease end to now plus expected, capped at leaseMost, when that is later than the current lease end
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

// left returns the time left until the deadline at now, and false once the watch is no longer armed
func (w *watch) left(now time.Time) (time.Duration, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.deadline.Sub(now), w.stage == stageArmed
}

// expire decides what the watch does once its deadline passed at now. The cpu argument is the processor seconds the process used so far,
// or -1 when the system does not report them, and last points to the reading at the start of the current window. A current progress
// lease wins outright and moves the deadline to the lease end, and the next window starts at cpu. Without a lease, a window that added
// at least cpuProgress seconds moves the deadline one timeout past now, maxExtensions times at most. When neither applies, the watch
// claims the fire transition. A missing reading counts as no progress, and a watch that a disarm claimed first is gone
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
		log.Warn().Msgf("The server start took longer than %.0f seconds, but the %s phase has a progress lease for %.0f more seconds, so the "+
			"startup watchdog keeps waiting.", w.timeout.Seconds(), phase, until.Sub(now).Seconds())
		return kept
	}
	if cpu >= 0 && *last >= 0 && cpu-*last >= cpuProgress && w.extensions < maxExtensions {
		used := cpu - *last
		*last = cpu
		w.extensions++
		w.deadline = now.Add(w.timeout)
		extensions := w.extensions
		w.mu.Unlock()
		log.Warn().Msgf("The server start took longer than %.0f seconds, but it used %.1f seconds of processor time in the last window, so "+
			"the startup watchdog extends its deadline (processor extension %d of %d). A phase that runs long on purpose takes a "+
			"progress lease instead.", w.timeout.Seconds(), used, extensions, maxExtensions)
		return kept
	}
	w.stage = stageFiring
	w.mu.Unlock()
	return fired
}

// extended returns the count of processor extensions the watch earned
func (w *watch) extended() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.extensions
}

// record returns the fire record as one JSON line in Python's json.dumps layout, with its keys in a fixed order: ts, tag, pid, timeout_s,
// elapsed_s, extensions, lease_count, last_lease_phase and exit_code. The phase is null when no lease named a phase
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

// isoformat writes the time in UTC like Python's datetime.isoformat: microseconds when they are not zero, and a +00:00 offset
func isoformat(t time.Time) string {
	t = t.UTC()
	if t.Nanosecond()/int(time.Microsecond) == 0 {
		return t.Format("2006-01-02T15:04:05-07:00")
	}
	return t.Format("2006-01-02T15:04:05.000000-07:00")
}

// run waits on the watch until a disarm or the fire. It checks the deadline at least every pollSlice, so a kick or a lease takes effect
// without busy waiting, and it returns at once when the watch is disarmed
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

// cpuSeconds returns the processor seconds this process used so far, its own and the system's for it, or -1 when the system does not
// report them
func cpuSeconds() float64 {
	return proc.ReadSelf().CPU()
}

// fire writes the forensics and ends the process with the watch's exit code. The escort starts first and ends the process after fireBound,
// even when a forensic step hangs on a lock that a wedged goroutine holds or on a hung disk. The order is the log line, the record and
// every goroutine stack in the dump file, every stack again on standard error, then the exit record. The dump file comes before standard
// error because a detached service can have a blocked standard error
func (s *Startup) fire(w *watch) {
	go w.escort()
	s.mu.Lock()
	logs, record := s.logs, s.record
	s.mu.Unlock()
	if logs == "" {
		logs = homeLogs()
	}
	now := time.Now()
	where := "standard error"
	if logs != "" {
		where = filepath.Join(logs, dumpFile)
	}
	log.Error().Msgf("icebath server did not start serving within %.0f seconds (%.0f seconds passed, %d processor extensions). No "+
		"progress lease or processor progress extends the start further, so the startup watchdog writes every goroutine stack to %s and "+
		"exits with code %d for the service manager to start the server again.", w.timeout.Seconds(), now.Sub(w.at).Seconds(),
		w.extended(), where, w.code)
	if logs != "" {
		dump(logs, w.record(now))
	}
	if err := pprof.Lookup("goroutine").WriteTo(os.Stderr, 2); err != nil {
		log.Debug().Err(err).Msg("The startup watchdog could not write the goroutine stacks to standard error.")
	}
	mark(record, w.code)
	close(w.done)
	proc.Exit(w.code)
}

// escort ends the process with the watch's exit code once fireBound passed, unless the fire path finished first. It does not log, write a
// file or take a lock, so a wedged goroutine cannot stop it
func (w *watch) escort() {
	timer := time.NewTimer(fireBound)
	defer timer.Stop()
	select {
	case <-w.done:
	case <-timer.C:
		proc.Exit(w.code)
	}
}

// dump appends the fire record and every goroutine stack to startup-watchdog.log in the logs folder. A dump file past dumpMost bytes moves
// to startup-watchdog.log.1 first, so the file stays bounded across many fires. A failure is logged at debug level and never stops the
// fire path
func dump(logs string, record []byte) {
	path := filepath.Join(logs, dumpFile)
	if err := os.MkdirAll(logs, 0o700); err != nil {
		log.Debug().Err(err).Str("path", path).Msg("The startup watchdog could not make the logs folder for its dump.")
		return
	}
	if info, err := os.Stat(path); err == nil && info.Size() > dumpMost {
		if err := os.Rename(path, path+".1"); err != nil {
			log.Debug().Err(err).Str("path", path).Msg("The startup watchdog could not move its full dump file aside.")
		}
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		log.Debug().Err(err).Str("path", path).Msg("The startup watchdog could not open its dump file.")
		return
	}
	defer f.Close()
	if _, err := f.Write(record); err != nil {
		log.Debug().Err(err).Str("path", path).Msg("The startup watchdog could not write its record.")
	}
	if err := pprof.Lookup("goroutine").WriteTo(f, 2); err != nil {
		log.Debug().Err(err).Str("path", path).Msg("The startup watchdog could not write the goroutine stacks.")
	}
}

// mark calls record with the exit code and StartupStalled on a separate goroutine and waits markWait at most, because a wedged goroutine
// may hold the lock that the record needs. A panic inside record is recovered, so the process still exits with its code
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

// homeLogs resolves the logs folder in the icebath folder the way profile.Home resolves the icebath folder, for a fire that comes before
// main.go set the logs folder. It returns an empty string when no folder resolves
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
