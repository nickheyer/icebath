// The log files of icebath: every record each process writes, routed to the logs folder of the profile it belongs to or, for a record of no
// profile, of the icebath folder: every record from the level the settings set, the warnings and errors apart, and the records of each part
// the settings name in a file of the part's own. Every text masked, every file turned over once it grows past its size, and several
// processes writing one safely. The log files every feature keeps are written the same way through File, Lines, Capture and Note. The
// terminal shows what the settings say of the log, which left to themselves is all of it while the log keeps every record, for finding
// out what went wrong, and otherwise none of it but the warnings and errors of icebath server, and nothing while the terminal app draws
// over it; a process that ended without stopping is told of at the next start, and what the runtime said as one crashed is kept
package logs

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	logsconfig "github.com/nickheyer/icebath/v2/internal/logs/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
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
	// What a person calls it, such as Chat apps
	Title string
	Path  string
}

type Logs struct {
	config *config.Config

	// The process serves every profile, as icebath server does, said as it starts, before anything of it can fail
	serving atomic.Bool

	mu sync.Mutex
	// Writer the records go through once open, nil before Open, and what sends them back where they went
	router *router
	back   func()
	// The log files every feature keeps for the profile of the settings, and the values the profile keeps that are secrets; nil until
	// main.go hands them over
	named func(cfg *config.Config) []Named
	known func(cfg *config.Config) []string
	// This process among those running, held until Close
	stamp *stamp
	// Ends the upkeep, and closes once it ended
	stop context.CancelFunc
	done chan struct{}
	// What hears each warning and error as it is written, nil until main.go hands it over; read without the lock, as records are written
	// while it is held
	watch atomic.Pointer[func(level zerolog.Level, profile string, fields map[string]string)]
}

func New(cfg *config.Config) *Logs {
	logsconfig.Register(cfg)
	// What is written before the settings are read is masked as every record is from then on
	logx.Out.Mask(redact.Logged)
	return &Logs{config: cfg}
}

// Has the logs list, and keep within their size, the log files every feature keeps for a profile, as the report of the install names them
func (l *Logs) Naming(named func(cfg *config.Config) []Named) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.named = named
}

// Has every record of a profile written with the values the profile keeps as secrets masked wherever they stand, besides the secrets the
// patterns know
func (l *Logs) Knowing(known func(cfg *config.Config) []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.known = known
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
	l.back = r.take()
	settings := r.settings.Load()
	if err := logx.Crashes(l.Path(Crashes), settings.size, settings.keep); err != nil {
		log.Warn().Err(err).Msg("What icebath says as it crashes can't be kept in crash.log")
	}
	l.stamp = l.begin(serving)
	ctx, stop := context.WithCancel(context.Background())
	l.stop, l.done = stop, make(chan struct{})
	go l.upkeep(ctx, r)
}

// Has the records go to the log files alone until the function given back is called, as the terminal app draws over the terminal they
// would be drawn on; nothing changes before Open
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

// Says this process stopped, stops writing the records to the files and closes them. A process that ends before its logs opened, as one
// whose start failed, wrote records no file took: the terminal shows of them what the settings say it shows of the log of this process
func (l *Logs) Close() error {
	l.mu.Lock()
	r, back, stop, done, stamp := l.router, l.back, l.stop, l.done, l.stamp
	l.router, l.back, l.stamp = nil, nil, nil
	l.mu.Unlock()
	if r == nil {
		logx.Show(showing(l.config.GetString(logsconfig.Level), l.config.GetString(logsconfig.Terminal), l.serving.Load()))
		console := logx.Console()
		for _, record := range logx.Out.Held() {
			masked, top := logx.Rewrite(record, redact.Logged)
			console.WriteLevel(levelOf(zerolog.NoLevel, top), masked)
		}
		return nil
	}
	stamp.end()
	stop()
	<-done
	back()
	return errors.Join(r.close(), stamp.release())
}

// Every while, as long as the logs are open: the settings read again each second, and each minute the secrets of the profiles written for
// lately read again and the files every feature keeps that grew past their size turned over
func (l *Logs) upkeep(ctx context.Context, r *router) {
	defer close(l.done)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	sweep := sweeper{}
	for i := 0; ; i++ {
		if i%60 == 0 {
			r.learn()
			l.sweep(r, sweep)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		r.read()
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
func (l *Logs) Rename(old, renamed string) error {
	if r := l.open(); r != nil {
		r.moved(old, renamed)
	}
	return nil
}

// The writer of the records, nil while the logs are not open
func (l *Logs) open() *router {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.router
}

// Why the log files of icebath of the profile could not be written last, each with since when, by path; none while every write goes through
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
