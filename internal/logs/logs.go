// Package logs routes structured process logs to profile and shared log files, masks secrets, manages log rotation, and tracks
// unexpected process exits.
package logs

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	logsconfig "github.com/lotekrelay/icebath/v2/internal/logs/config"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/logx"
)

// Standard icebath log filenames within a logs folder.
const (
	// Main records all entries at or above the configured log level.
	Main = "icebath.log"
	// Errors records warnings and errors regardless of the configured log level.
	Errors = "errors.log"
	// Crashes captures runtime crash output in the shared logs folder.
	Crashes = "crash.log"
)

// folder is the logs subdirectory name inside the icebath root and each profile directory.
const folder = "logs"

// Named describes a feature-owned log file displayed in status and rotated during sweeps.
type Named struct {
	Title string
	Path  string
	// Held is set for a log a process writes through a descriptor it keeps open, which is rotated in place (logx.Trim).
	Held bool
}

// Logs routes the records of the server's process to the log files of each profile and to the shared ones, and to the console as the
// settings say. Every process that logs through it is an icebath server: the standalone program or a program that embeds one.
type Logs struct {
	config *config.Config

	// embedded is set when the server runs inside a program that embeds it
	embedded atomic.Bool
	// quiet counts the Quiet calls whose back has not run yet. While it is above zero no record reaches the console.
	quiet atomic.Int32

	// live stores the active router once logs open, read lock-free because config callbacks may hold config locks.
	live atomic.Pointer[router]
	// earlyMu guards early, which tracks profiles referenced before logs open so Open asks for their secrets.
	earlyMu sync.Mutex
	early   map[string]bool

	mu     sync.Mutex
	router *router
	back   func()
	named  func(cfg *config.Config) []Named
	known  func(cfg *config.Config) []string
	// started records when logs opened for computing elapsed uptime on Close.
	started   time.Time
	watch     atomic.Pointer[func(level zerolog.Level, profile string, fields map[string]string)]
	tell      func(text string)
	outliving func() bool

	// upkeepMu guards the background upkeep apart from mu, since the router asks for the upkeep while it routes a record, which Open
	// does while it holds mu.
	upkeepMu sync.Mutex
	// upkept is set once the upkeep was asked for, which runs while logs are open, and shut once Close ran
	upkept, shut bool
	// stop ends the background upkeep and done closes once it returned, both nil while it does not run
	stop context.CancelFunc
	done chan struct{}
}

// sweepEvery is how often feature-owned logs are checked for rotation while external child processes may be writing to them.
const sweepEvery = time.Minute

// Outliving sets the callback reporting whether external child processes may still be writing feature logs.
func (l *Logs) Outliving(running func() bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.outliving = running
}

// outside reports whether feature-owned logs should be swept for rotation.
func (l *Logs) outside() bool {
	l.mu.Lock()
	running := l.outliving
	l.mu.Unlock()
	return running == nil || running()
}

// Telling sets the callback used to display detected unexpected process exits to the user.
func (l *Logs) Telling(tell func(text string)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.tell = tell
}

// opened stores the currently open Logs instance for emergency flushes such as double-SIGINT.
var opened atomic.Pointer[Logs]

// New registers the log settings in cfg and returns the logs of the server it configures, which buffer records in memory until Open.
func New(cfg *config.Config) *Logs {
	logsconfig.Register(cfg)
	// Mask buffered pre-open records using credential patterns immediately.
	logx.Out().Mask(patterns)
	l := &Logs{config: cfg, early: map[string]bool{}}
	// Track profile config changes and runtime secret additions from startup so Open asks for those secrets.
	cfg.Fresh(l.freshened)
	redact.Hearing(l.freshened)
	return l
}

// freshened marks a profile's secrets as dirty when its config or runtime secrets change without acquiring Open or config locks.
func (l *Logs) freshened(profile string) {
	l.earlyMu.Lock()
	if l.early != nil {
		if profile != "" {
			l.early[profile] = true
		}
		l.earlyMu.Unlock()
		return
	}
	l.earlyMu.Unlock()
	if r := l.live.Load(); r != nil {
		r.freshened(profile)
	}
}

// beforeOpen returns profiles referenced before logs opened.
func (l *Logs) beforeOpen() []string {
	l.earlyMu.Lock()
	defer l.earlyMu.Unlock()
	return slices.Collect(maps.Keys(l.early))
}

// Naming registers the callback returning feature-owned log files for status and rotation.
func (l *Logs) Naming(named func(cfg *config.Config) []Named) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.named = named
}

// Knowing registers the callback returning secret values for a profile so log records redact them before writing.
func (l *Logs) Knowing(known func(cfg *config.Config) []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.known = known
	if l.router != nil {
		l.router.know(known)
	}
}

// Watching registers a listener invoked for each masked warning and error written to logs.
func (l *Logs) Watching(watch func(level zerolog.Level, profile string, fields map[string]string)) {
	l.watch.Store(&watch)
}

// heard forwards masked warning and error fields to the registered watcher.
func (l *Logs) heard(level zerolog.Level, profile string, fields map[string]string) {
	if watch := l.watch.Load(); watch != nil && fields != nil && level >= zerolog.WarnLevel && level <= zerolog.PanicLevel {
		(*watch)(level, profile, fields)
	}
}

// Named returns feature-owned log files for cfg, or nil before Naming is called.
func (l *Logs) Named(cfg *config.Config) []Named {
	l.mu.Lock()
	named := l.named
	l.mu.Unlock()
	if named == nil {
		return nil
	}
	return named(cfg)
}

// Folder returns the shared logs directory path.
func (l *Logs) Folder() string {
	return FolderIn(l.config.Dir())
}

// FolderIn returns the shared logs folder inside the settings folder dir.
func FolderIn(dir string) string {
	return filepath.Join(dir, folder)
}

// FolderOf returns the logs directory for profile, or the shared logs directory if profile is empty.
func (l *Logs) FolderOf(profile string) string {
	if profile == "" {
		return l.Folder()
	}
	return filepath.Join(l.config.ProfileDir(profile), folder)
}

// Path returns the path to name inside the shared logs directory.
func (l *Logs) Path(name string) string {
	return filepath.Join(l.Folder(), name)
}

// Embeds marks this process as a program that runs an icebath server in its own process, which the record of the start names.
func (l *Logs) Embeds() {
	l.embedded.Store(true)
}

// Open starts routing logs to disk and console according to settings, replaying buffered startup records. Repeated calls are no-ops.
// Until Upkeep starts the background upkeep, a record waits in memory while its profile's secrets are not learned yet, and Close writes
// it.
func (l *Logs) Open() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.router != nil {
		return
	}
	// A Quiet that began before logs opened holds the console from the first record the router replays.
	r := newRouter(l)
	l.router = r
	// Store live router before replaying or tracking so concurrent changes queue pending secret refreshes.
	l.live.Store(r)
	opened.Store(l)
	// Redact learned profile secrets in feature-owned logs as well.
	redact.Learned(r.lines)
	l.earlyMu.Lock()
	early := l.early
	l.early = nil
	l.earlyMu.Unlock()
	for profile := range early {
		r.track(profile)
	}
	settings := r.settings.Load()
	r.track(settings.profile)
	// Configure crash logging before routing records so the shared logs folder exists for waiting markers.
	if err := logx.Crashes(l.Path(Crashes), settings.size, settings.keep); err != nil {
		log.Warn().Err(err).Msg("Failed to configure crash.log")
	}
	l.back = r.take()
	l.started = time.Now()
	l.begin()
	l.upkeepMu.Lock()
	if l.upkept && !l.shut {
		l.keeping(r)
	}
	l.upkeepMu.Unlock()
}

// Upkeep starts the background upkeep of open logs: following log settings, learning profile secrets, writing the records that waited
// for them, and rotating feature-owned logs. A call before Open starts it when logs open. The router also calls it once records pile up
// waiting for secrets. Repeated calls do nothing, and so does a call after Close.
func (l *Logs) Upkeep() {
	l.upkeepMu.Lock()
	defer l.upkeepMu.Unlock()
	if l.upkept {
		return
	}
	l.upkept = true
	if r := l.live.Load(); r != nil && !l.shut {
		l.keeping(r)
	}
}

// keeping starts the background upkeep for r unless it runs already. Callers hold l.upkeepMu.
func (l *Logs) keeping(r *router) {
	if l.done != nil {
		return
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	l.stop, l.done = stop, done
	go l.upkeep(ctx, r, done)
}

// Quiet stops log records from reaching the console until back runs. It holds before logs open, while they are open and after they
// close, and it nests: the console hears records again once the back of every Quiet ran.
func (l *Logs) Quiet() (back func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.quiet.Add(1)
	if l.router != nil {
		l.router.console.Store(false)
	}
	return sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.quiet.Add(-1) == 0 && l.router != nil {
			l.router.console.Store(true)
		}
	})
}

// hushed passes records to to unless Quiet holds the console.
type hushed struct {
	logs *Logs
	to   zerolog.LevelWriter
}

func (h hushed) Write(record []byte) (int, error) {
	return h.WriteLevel(zerolog.NoLevel, record)
}

func (h hushed) WriteLevel(level zerolog.Level, record []byte) (int, error) {
	if h.logs.quiet.Load() > 0 {
		return len(record), nil
	}
	return h.to.WriteLevel(level, record)
}

// Close flushes queued records, stops file logging, and closes open log files. If called before Open, buffered records are masked and
// written to the console.
func (l *Logs) Close() error {
	l.mu.Lock()
	r, started, known := l.router, l.started, l.known
	l.router, l.back = nil, nil
	l.mu.Unlock()
	l.upkeepMu.Lock()
	stop, done := l.stop, l.done
	l.stop, l.done, l.shut = nil, nil, true
	l.upkeepMu.Unlock()
	if r == nil {
		logx.Show(showing(l.config.GetString(logsconfig.Level), l.config.GetString(logsconfig.Console)))
		l.unopened(logx.Out().Held(), known)
		return nil
	}
	l.end(started)
	if done != nil {
		stop()
		<-done
	}
	// Here the secrets that waiting records need are learned, and the records are written with the times they were logged at. When the
	// upkeep never ran, this writes every one of them.
	r.settleAll()
	logx.Out().Route(hushed{logs: l, to: r.closing()})
	r.settleAll()
	return r.close()
}

// unopened flushes pre-open records to the console and installs a masking writer for any subsequent logs when closing before Open.
func (l *Logs) unopened(held [][]byte, known func(cfg *config.Config) []string) {
	var console zerolog.LevelWriter = hushed{logs: l, to: logx.Console()}
	learned := map[string][]string{}
	for _, record := range held {
		masked, top := rewritten(record, patterns)
		if values := l.secretsFor(known, top["profile"], learned); len(values) > 0 {
			masked, _ = logx.Rewrite(masked, masksOf(values).apply)
		}
		console.WriteLevel(levelOf(zerolog.NoLevel, top), masked)
	}
	l.secretsFor(known, "", learned)
	var every []string
	for _, values := range learned {
		every = append(every, values...)
	}
	logx.Out().Route(late{console: console, learned: masksOf(secretsOf(nil, nil, every))})
}

// late writes masked console records after an unopened Logs instance closes.
type late struct {
	console zerolog.LevelWriter
	learned *masks
}

func (w late) Write(record []byte) (int, error) {
	return w.WriteLevel(zerolog.NoLevel, record)
}

func (w late) WriteLevel(level zerolog.Level, record []byte) (int, error) {
	masked, top := rewritten(record, func(text string) string { return w.learned.apply(patterns(text)) })
	if _, err := w.console.WriteLevel(levelOf(level, top), masked); err != nil {
		return 0, err
	}
	return len(record), nil
}

// secretsFor loads cached profile secrets from config for pre-open record redaction.
func (l *Logs) secretsFor(known func(cfg *config.Config) []string, field string, learned map[string][]string) []string {
	if known == nil {
		return nil
	}
	profiles := []string{field}
	if field == "" || !l.config.Exists(field) {
		profiles = append(l.beforeOpen(), l.config.Profile())
	}
	var values []string
	for _, profile := range profiles {
		if !config.Named(profile) {
			continue
		}
		read, ok := learned[profile]
		if !ok {
			read = secretsOf(known, l.config.In(profile), nil)
			learned[profile] = read
		}
		values = append(values, read...)
	}
	return secretsOf(nil, nil, values)
}

// Masked redacts secrets and credential patterns in text for profile without waiting or acquiring config locks.
func (l *Logs) Masked(profile, text string) string {
	text = patterns(text)
	if r := l.live.Load(); r != nil {
		return r.outward(profile, text)
	}
	return text
}

// Hide waits for pending profile secret refreshes before redacting text via Masked. Callers must not hold config locks.
func (l *Logs) Hide(profile, text string) string {
	if r := l.live.Load(); r != nil {
		r.catchUp()
	}
	return l.Masked(profile, text)
}

// Spill immediately flushes queued records during abrupt shutdown, masking any unlearned profile records conservatively. Safe from any
// goroutine.
func (l *Logs) Spill() {
	r := l.live.Load()
	if r == nil {
		return
	}
	learned := make(chan struct{})
	go func() {
		defer close(learned)
		r.catchUp()
	}()
	select {
	case <-learned:
	case <-time.After(spillWait):
	}
	r.flushReady()
	r.spill()
}

// Spill flushes queued records on the currently open Logs instance during emergency exit.
func Spill() {
	if l := opened.Load(); l != nil {
		l.Spill()
	}
}

// upkeep processes config updates, secret refreshes, queued record flushes, and periodic feature-log rotation until ctx ends, then closes
// done.
func (l *Logs) upkeep(ctx context.Context, r *router, done chan struct{}) {
	defer close(done)
	unfollow := l.config.Follow(r.stir)
	defer unfollow()
	// Re-read settings once Follow is active to catch changes made during startup.
	r.changed.Store(true)
	sweep := sweeper{}
	l.sweep(r, sweep)
	// Watch the running processes directory so child process starts trigger rotation checks.
	watch := fsx.NewWatch(running.Folder(l.config.Dir()))
	defer watch.Close()
	next := time.Now().Add(sweepEvery)
	for {
		r.keep()
		var timer *time.Timer
		var due <-chan time.Time
		if l.outside() || !watch.Works() {
			timer = time.NewTimer(time.Until(next))
			due = timer.C
		}
		select {
		case <-ctx.Done():
		case <-r.wake:
		case <-watch.Changed():
		case <-due:
			if l.outside() {
				l.sweep(r, sweep)
			}
			next = time.Now().Add(sweepEvery)
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// Delete closes and forgets open log handles for a deleted profile while retaining its secret masks.
func (l *Logs) Delete(profile string) error {
	if r := l.open(); r != nil {
		r.forget(profile)
	}
	return nil
}

// Stop temporarily routes profile logs to the shared folder while the profile directory is moved.
func (l *Logs) Stop(profile string) error {
	if r := l.open(); r != nil {
		r.hold(profile)
	}
	return nil
}

// Move restores profile log routing to the renamed profile directory and re-learns its secrets.
func (l *Logs) Move(old, renamed string) ([]string, error) {
	if r := l.open(); r != nil {
		r.moved(old, renamed)
	}
	return nil, nil
}

// open returns the active router, or nil when logs are closed.
func (l *Logs) open() *router {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.router
}

// Failing returns log file paths with active write failures.
func (l *Logs) Failing() map[string]Failure {
	r := l.open()
	if r == nil {
		return nil
	}
	return r.failing()
}

// Failure describes an active write error on a log file.
type Failure struct {
	Err   error
	Since time.Time
}
