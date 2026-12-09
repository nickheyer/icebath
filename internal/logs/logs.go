// The log files of icebath: every record each process writes, routed to the logs folder of the profile it belongs to or, for a record of no
// profile, of the icebath folder: every record from the level the settings set, the warnings and errors apart, and the records of each part
// the settings name in a file of the part's own. Every text masked, every file turned over once it grows past its size, and several
// processes writing one safely. The log files every feature keeps are written the same way through File, Lines, Capture and Note. The
// terminal shows what the settings say of the log, which left to themselves is all of it while the log keeps every record, for finding
// out what went wrong, and otherwise none of it but the warnings and errors of icebath server, and nothing while the terminal app draws
// over it. A process that ended without stopping is told of at the next start, and what the runtime said as one crashed is kept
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

	"github.com/nickheyer/icebath/v2/internal/config"
	logsconfig "github.com/nickheyer/icebath/v2/internal/logs/config"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/logx"
)

// Names of the log files of icebath in a logs folder
const (
	// Every record from the level the settings set
	Main = "icebath.log"
	// Warnings and errors alone, whatever the level
	Errors = "errors.log"
	// What the runtime says as a process dies, in the logs folder of the icebath folder
	Crashes = "crash.log"
)

// Folder of the logs in the icebath folder and in the folder of each profile
const folder = "logs"

// A log file a feature keeps, as the features name theirs in the report of the install
type Named struct {
	// What a user calls it, such as Chat apps
	Title string
	Path  string
}

type Logs struct {
	config *config.Config

	// The process serves every profile, as icebath server does, said as it starts, before anything of it can fail
	serving atomic.Bool

	// Writer the records go through once the logs opened, nil before. Read without the lock, as the settings tell of a change holding
	// their own lock while Open holds this one and reads them
	live atomic.Pointer[router]
	// Profiles whose values came into the process before the logs opened, nil once they opened: their secrets are learned as they open
	earlyMu sync.Mutex
	early   map[string]bool

	mu sync.Mutex
	// Writer the records go through once open, nil before Open and after Close, and what sends them back where they went
	router *router
	back   func()
	// The log files every feature keeps for the profile of the settings, and the values the profile keeps that are secrets. nil until
	// main.go hands them over
	named func(cfg *config.Config) []Named
	known func(cfg *config.Config) []string
	// When the logs opened, which the line saying the process stopped counts from
	started time.Time
	// Ends the upkeep, and closes once it ended
	stop context.CancelFunc
	done chan struct{}
	// What hears each warning and error as it is written, nil until main.go hands it over. Read without the lock, as records are written
	// while it is held
	watch atomic.Pointer[func(level zerolog.Level, profile string, fields map[string]string)]
	// What tells the user of each process found ended without stopping, nil for the log alone
	tell func(text string)
	// Whether a program icebath started may still run and write a log of its own, nil until main.go hands it over
	outliving func() bool
}

// How often the files every feature keeps are looked at while a program icebath started may still run and write one of them
const sweepEvery = time.Minute

// Has the files every feature keeps looked at for their size only while a program icebath started may still run and write one of them,
// as running says. Until it is handed over they are looked at every minute
func (l *Logs) Outliving(running func() bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.outliving = running
}

// Whether the files every feature keeps are to be looked at for their size now
func (l *Logs) outside() bool {
	l.mu.Lock()
	running := l.outliving
	l.mu.Unlock()
	return running == nil || running()
}

// Has each process of the settings folder found ended without stopping told to the user as well, once, by the process that finds it
func (l *Logs) Telling(tell func(text string)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.tell = tell
}

// The logs open in this process, for what ends it from outside them, such as a second stop signal
var opened atomic.Pointer[Logs]

func New(cfg *config.Config) *Logs {
	logsconfig.Register(cfg)
	// What is written before the settings are read is masked as every record is from then on
	logx.Out.Mask(patterns)
	l := &Logs{config: cfg, early: map[string]bool{}}
	// Told from the start, so a profile whose values came in before the logs open has its secrets learned as they open: by the settings,
	// and by what gets a secret at run time, such as a request that carries a key a sign-in returned
	cfg.Fresh(l.freshened)
	redact.Hearing(l.freshened)
	return l
}

// freshened handles a settings change to values a profile reads, where an empty profile means every profile. Once the logs are open, the
// writer records the change. Before that, the profile is saved so that its secrets are learned when the logs open. It does not take the
// settings lock or any lock that Open holds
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

// Profiles whose values came into the process before the logs opened
func (l *Logs) beforeOpen() []string {
	l.earlyMu.Lock()
	defer l.earlyMu.Unlock()
	return slices.Collect(maps.Keys(l.early))
}

// Has the logs list, and keep within their size, the log files every feature keeps for a profile, as the report of the install names them
func (l *Logs) Naming(named func(cfg *config.Config) []Named) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.named = named
}

// Has every record of a profile written with the values the profile keeps as secrets masked wherever they stand, besides the secrets the
// patterns know. From here a record of a profile waits while something the profile reads changed since its secrets were learned
func (l *Logs) Knowing(known func(cfg *config.Config) []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.known = known
	// The profiles written for before are learned now
	if l.router != nil {
		l.router.know(known)
	}
}

// Has every warning and error the log writes handed to watch as it is written: its level, the profile it is of, empty for none, and the
// fields of the record that are text by name, masked as the files take them
func (l *Logs) Watching(watch func(level zerolog.Level, profile string, fields map[string]string)) {
	l.watch.Store(&watch)
}

// Hands a warning or an error to what hears them, when something does
func (l *Logs) heard(level zerolog.Level, profile string, fields map[string]string) {
	if watch := l.watch.Load(); watch != nil && fields != nil && level >= zerolog.WarnLevel && level <= zerolog.PanicLevel {
		(*watch)(level, profile, fields)
	}
}

// The log files every feature keeps for the profile of the settings, none before main.go handed the way to them over
func (l *Logs) Named(cfg *config.Config) []Named {
	l.mu.Lock()
	named := l.named
	l.mu.Unlock()
	if named == nil {
		return nil
	}
	return named(cfg)
}

// Folder of the logs of the icebath folder, which take the records of no profile
func (l *Logs) Folder() string {
	return filepath.Join(l.config.Dir(), folder)
}

// Folder of the logs of the profile, that of the icebath folder for none
func (l *Logs) FolderOf(profile string) string {
	if profile == "" {
		return l.Folder()
	}
	return filepath.Join(l.config.ProfileDir(profile), folder)
}

// File of the log of the name in the logs folder of the icebath folder
func (l *Logs) Path(name string) string {
	return filepath.Join(l.Folder(), name)
}

// Says this process serves every profile, as icebath server does: a record of it that names no profile belongs to none, where a window's
// belongs to the profile it works on, and the terminal shows what the settings say a server's shows, of a start that fails before the logs
// opened too
func (l *Logs) Serves() {
	l.serving.Store(true)
}

// Starts writing the records of this process to the log files as the settings say, the records written since it started first. The
// terminal shows what the settings say it shows from here, of the records written since the process started too, none of which it showed
// before the settings were read. Opening again changes nothing
func (l *Logs) Open() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.router != nil {
		return
	}
	serving := l.serving.Load()
	r := newRouter(l, serving)
	l.router = r
	// Changes are counted by the writer from here, before any record is routed, so a record holding a value read after a change waits for
	// the secrets learned again
	l.live.Store(r)
	opened.Store(l)
	// Every line of a log a feature keeps is masked by the values learned too
	redact.Learned(r.lines)
	l.earlyMu.Lock()
	early := l.early
	l.early = nil
	l.earlyMu.Unlock()
	// The profiles whose values came in before, and the one the process works on, whose variables are this process's own, are learned
	// before any record of them, or of no profile, is written
	for profile := range early {
		r.track(profile)
	}
	settings := r.settings.Load()
	r.track(settings.profile)
	// Made before the records are taken, so the logs folder is there for the mark of the records that wait
	if err := logx.Crashes(l.Path(Crashes), settings.size, settings.keep); err != nil {
		log.Warn().Err(err).Msg("What icebath says as it crashes can't be kept in crash.log")
	}
	l.back = r.take()
	l.started = time.Now()
	l.begin(serving)
	ctx, stop := context.WithCancel(context.Background())
	l.stop, l.done = stop, make(chan struct{})
	go l.upkeep(ctx, r)
}

// Has the records go to the log files alone until the function given back is called, as the terminal app draws over the terminal they
// would be drawn on. Nothing changes before Open
func (l *Logs) Alone() (back func()) {
	l.mu.Lock()
	r := l.router
	l.mu.Unlock()
	if r == nil {
		return func() {}
	}
	r.terminal.Store(false)
	return func() { r.terminal.Store(true) }
}

// Close logs that this process stopped, stops writing records to the files and closes them. A process that ends before its logs open,
// such as after a failed start, has records that were never written to a file: they go to the terminal, filtered by the log settings for
// this process
func (l *Logs) Close() error {
	l.mu.Lock()
	r, stop, done, started, known := l.router, l.stop, l.done, l.started, l.known
	l.router, l.back = nil, nil
	l.mu.Unlock()
	if r == nil {
		logx.Show(showing(l.config.GetString(logsconfig.Level), l.config.GetString(logsconfig.Terminal), l.serving.Load()))
		l.unopened(logx.Out.Held(), known)
		return nil
	}
	l.end(started)
	stop()
	<-done
	// Records still waiting for the secrets of their profile are written once those are learned
	r.settleAll()
	// From here records go to the terminal alone, masked by the patterns and by every value learned of every profile, with everything that
	// reads as a secret masked too while a change is not learned, as nothing writes what waits any more
	logx.Out.Route(r.closing())
	// Those that came to the router before it let go of the records
	r.settleAll()
	return r.close()
}

// Writes the records held since the process started to the terminal alone, as far as it shows the log, as logs that never opened close:
// each without its Unicode TAG characters, in the names of its fields too, and with every text masked by the patterns and by the values of
// the profile it is of. Every record written from then on goes to the terminal the same way, masked by the patterns and by every value
// learned here. Those are read once now, as a record may be written holding a lock of the settings
func (l *Logs) unopened(held [][]byte, known func(cfg *config.Config) []string) {
	console := logx.Console()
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
	logx.Out.Route(late{console: console, learned: masksOf(secretsOf(nil, nil, every))})
}

// Writer of the records written once logs that never opened closed: each goes to the terminal alone, as far as the terminal shows the log,
// without its Unicode TAG characters and with every text masked by the patterns and by the values learned
type late struct {
	console zerolog.LevelWriter
	learned *masks
}

// A record handed over with no level is one of no level
func (w late) Write(record []byte) (int, error) {
	return w.WriteLevel(zerolog.NoLevel, record)
}

// A record of no level given is shown by the level it names
func (w late) WriteLevel(level zerolog.Level, record []byte) (int, error) {
	masked, top := rewritten(record, func(text string) string { return w.learned.apply(patterns(text)) })
	if _, err := w.console.WriteLevel(levelOf(level, top), masked); err != nil {
		return 0, err
	}
	return len(record), nil
}

// Values that mask a record written before the logs opened: those of the profile it names when this computer has it, otherwise those of the
// profile this process works on and of every profile whose values came in, read through their settings alone. None before main.go handed
// the way to them over. Each profile is read once through learned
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

// The text masked as a record of the profile is, of no profile for none, without waiting: by the patterns, every value the vault filled
// and the secrets learned of it, or, while something it reads changed since they were, with everything that reads as a secret masked too.
// Safe holding any lock, as what tells a person something may hold one of the settings
func (l *Logs) Masked(profile, text string) string {
	text = patterns(text)
	if r := l.live.Load(); r != nil {
		return r.outward(profile, text)
	}
	return text
}

// The text masked as Masked does once the secrets of every profile that is behind are learned, as it leaves the process, such as a notice
// a window takes. Only for a caller that holds no lock of the settings
func (l *Logs) Hide(profile, text string) string {
	if r := l.live.Load(); r != nil {
		r.catchUp()
	}
	return l.Masked(profile, text)
}

// Writes every record that waits for the secrets of its profile at once, as the process ends without closing its logs, such as when its
// cleanup hangs or a second stop signal ends it: masked by the secrets learned within spillWait, the rest with everything that reads as a
// secret masked too, each saying so. Never one unmasked and never one left out. Safe on any goroutine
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

// Spill of the logs open in this process, for what ends it from outside them, such as a second stop signal
func Spill() {
	if l := opened.Load(); l != nil {
		l.Spill()
	}
}

// Keeps the logs as long as they are open, woken only by what is due: the settings read again as anything they come from changes; the
// secrets of a profile learned as its values come in or it is first written for, and again as anything it reads changes, and what waited
// for them written. And every minute, while a program icebath started may still run and write a log of its own, the files every feature
// keeps that grew past their size turned over. The files of icebath turn over as a record that takes them past their size is written
func (l *Logs) upkeep(ctx context.Context, r *router) {
	defer close(l.done)
	unfollow := l.config.Follow(r.stir)
	defer unfollow()
	// The router read the settings as it was made, before they were followed: they are read once more now, so a change between the two is
	// taken up
	r.changed.Store(true)
	sweep := sweeper{}
	l.sweep(r, sweep)
	// A program icebath starts is written in the records of the processes, so their folder changing says when to sweep again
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

// Lets go of the log files of a profile deleted, whose folder went with them
func (l *Logs) Delete(profile string) error {
	if r := l.open(); r != nil {
		r.forget(profile)
	}
	return nil
}

// Lets go of the log files of the profile before its folder moves, its records written to the files of the icebath folder until it
// moved
func (l *Logs) Stop(profile string) error {
	if r := l.open(); r != nil {
		r.hold(profile)
	}
	return nil
}

// Writes the records of the profile to the files of its folder again once it moved to its new name
func (l *Logs) Move(old, renamed string) ([]string, error) {
	if r := l.open(); r != nil {
		r.moved(old, renamed)
	}
	return nil, nil
}

// The writer of the records, nil while the logs are not open
func (l *Logs) open() *router {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.router
}

// Why the log files of icebath of the profile could not be written last, each with since when, by path. None while every write goes through
func (l *Logs) Failing() map[string]Failure {
	r := l.open()
	if r == nil {
		return nil
	}
	return r.failing()
}

// A log file whose writes fail
type Failure struct {
	Err   error
	Since time.Time
}
