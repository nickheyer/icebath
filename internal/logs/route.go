package logs

import (
	"bytes"
	"errors"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog"

	"github.com/nickheyer/icebath/v2/internal/config"
	logsconfig "github.com/nickheyer/icebath/v2/internal/logs/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/logx"
)

// How long the records of a profile go to the files of the icebath folder once its folder is about to move, for a move that never said it
// was done
const holdFor = 30 * time.Second

// How long a profile records were written for counts as one whose secrets are read again every while
const seenFor = 10 * time.Minute

// Fewest characters a value a profile keeps as a secret must have to be masked wherever it stands, so a short word that happens to be a
// value is not taken out of every record
const knownLeast = 8

// Level a setting of the logs names, zerolog.Disabled for off: by its value, or by any word a log calls a level by, in any case, as a
// variable may hold it, such as DEBUG or warning; false for a value that names none
func leastOf(said string) (zerolog.Level, bool) {
	said = strings.TrimSpace(said)
	if strings.EqualFold(said, logsconfig.Off) {
		return zerolog.Disabled, true
	}
	word, ok := Weight(said)
	if !ok {
		return zerolog.NoLevel, false
	}
	level, err := zerolog.ParseLevel(word)
	return level, err == nil
}

// Least level the logs of every record take, as Detail says it: info for a value that names no level
func kept(said string) zerolog.Level {
	if level, ok := leastOf(said); ok && level != zerolog.Disabled {
		return level
	}
	return zerolog.InfoLevel
}

// Least level of the records the terminal shows while the app does not draw on it, zerolog.Disabled for none, by what Detail and On the
// terminal say: the level On the terminal names, and left to itself every record the logs keep while they keep those of debug or of a
// level below it, as the log on the terminal is for finding out what went wrong. Otherwise it shows nothing of the log of a window or
// a command, and the warnings and errors of a process that serves every profile, as icebath server does, which has no screen to say
// them on
func showing(detail, terminal string, serving bool) zerolog.Level {
	if level, ok := leastOf(terminal); ok {
		return level
	}
	switch level := kept(detail); {
	case level <= zerolog.DebugLevel:
		return level
	case serving:
		return zerolog.WarnLevel
	}
	return zerolog.Disabled
}

// What the terminal of this process shows of the log while the app does not draw on it, as the settings given say: whether any of it,
// and whether every record the logs keep
func (l *Logs) Shown(cfg *config.Config) (some, all bool) {
	least := showing(cfg.GetString(logsconfig.Level), cfg.GetString(logsconfig.Terminal), l.serving.Load())
	return least != zerolog.Disabled, least <= kept(cfg.GetString(logsconfig.Level))
}

// Level of a record handed over with the level given, which one handed over with none takes from the level it names among its fields
func levelOf(level zerolog.Level, top map[string]string) zerolog.Level {
	if level == zerolog.NoLevel && top[zerolog.LevelFieldName] != "" {
		if said, err := zerolog.ParseLevel(top[zerolog.LevelFieldName]); err == nil {
			return said
		}
	}
	return level
}

// What the settings say of the logs, as last read
type settings struct {
	// Least level the logs of every record take
	level zerolog.Level
	// Least level any file takes: the logs of every record, errors.log from warnings up, and the parts kept apart from info up
	least zerolog.Level
	// Size a log turns over at and the older files kept
	size int64
	keep int
	// Parts whose records go to a file of their own too
	apart []string
	// Profile the process works on, read here rather than as a record is written, since reading it takes the lock of the settings, which
	// the settings may hold as they write a record
	profile string
	// Values of the settings of the levels as they were last applied, so a level another part of the process set holds until they change
	levelSaid, shownSaid string
}

// Writer every record of the process goes through once the logs are open: one pass over each masks every text in it and reads where it
// belongs, then it goes to the files of its profile and to the terminal
type router struct {
	logs *Logs
	// The process serves every profile, so a record that names none belongs to none
	serving bool
	console zerolog.LevelWriter
	// Whether records are drawn on the terminal too, false while the terminal app draws over it
	terminal atomic.Bool
	settings atomic.Pointer[settings]

	mu sync.Mutex
	// Files open, by path
	files map[string]*logx.File
	// Profiles whose folders are about to move, by when that was said
	held map[string]time.Time
	// Values each profile keeps as secrets, the longest first, and when records were last written for each
	secrets map[string][]string
	seen    map[string]time.Time
}

func newRouter(l *Logs, serving bool) *router {
	r := &router{logs: l, serving: serving, console: logx.Console(), files: map[string]*logx.File{}, held: map[string]time.Time{},
		secrets: map[string][]string{}, seen: map[string]time.Time{}}
	r.terminal.Store(true)
	r.read()
	return r
}

// Reads the settings again, applying the levels when they changed and the size to every file open
func (r *router) read() {
	cfg := r.logs.config
	now := &settings{size: int64(cfg.GetInt(logsconfig.MaxSize)), keep: max(cfg.GetInt(logsconfig.Backups), 0),
		levelSaid: cfg.GetString(logsconfig.Level), shownSaid: cfg.GetString(logsconfig.Terminal), profile: cfg.Profile()}
	now.level = kept(now.levelSaid)
	for _, part := range cfg.GetStringSlice(logsconfig.Apart) {
		if part = strings.ToLower(strings.TrimSpace(part)); part != "" && !strings.ContainsAny(part, `/\.`) && !slices.Contains(now.apart, part) {
			now.apart = append(now.apart, part)
		}
	}
	// The process writes what the least of the files takes, so warnings reach errors.log and the parts their files whatever Detail says
	now.least = min(now.level, zerolog.WarnLevel)
	if len(now.apart) > 0 {
		now.least = min(now.least, zerolog.InfoLevel)
	}
	was := r.settings.Swap(now)
	if was == nil || was.least != now.least {
		logx.SetLevel(now.least)
	}
	// What the terminal shows follows Detail too while On the terminal leaves it to itself
	if was == nil || was.shownSaid != now.shownSaid || was.levelSaid != now.levelSaid {
		logx.Show(showing(now.levelSaid, now.shownSaid, r.serving))
	}
	if was != nil && (was.size != now.size || was.keep != now.keep) {
		r.mu.Lock()
		for _, file := range r.files {
			file.Limit(now.size, now.keep)
		}
		r.mu.Unlock()
	}
}

func (r *router) Write(record []byte) (int, error) {
	return r.WriteLevel(zerolog.NoLevel, record)
}

func (r *router) WriteLevel(level zerolog.Level, record []byte) (int, error) {
	r.route(level, record, r.terminal.Load())
	return len(record), nil
}

// Takes the records of the process from here, and gives what sends them back where they went: those written from now on first, so none
// written meanwhile is left with neither, then those kept since the process started
func (r *router) take() (back func()) {
	back = logx.Out.Route(r)
	for _, record := range logx.Out.Held() {
		r.replay(record)
	}
	return back
}

// Writes a record written before the logs were open to the files it belongs to and to the terminal, which showed none of them before
// the settings said what it shows
func (r *router) replay(record []byte) {
	r.route(zerolog.NoLevel, record, r.terminal.Load())
}

// Writes the record, every text in it masked, to the files it belongs to and, when shown, to the terminal, which draws what it shows of
// the log. A record of no level given takes the level it names
func (r *router) route(level zerolog.Level, record []byte, shown bool) {
	s := r.settings.Load()
	masked, top := logx.Rewrite(record, redact.Logged)
	level = levelOf(level, top)
	profile, named := r.profileOf(top["profile"], s)
	if profile != "" {
		masked = r.secret(profile, masked)
		if !named {
			masked = with(masked, "profile", profile)
		}
	}
	r.logs.heard(level, profile, top)
	dir, own := r.logs.FolderOf(r.where(profile)), r.logs.Folder()
	for _, name := range targets(level, top[zerolog.CallerFieldName], s) {
		if _, err := r.file(dir, name, s).Write(masked); err == nil || dir == own {
			continue
		}
		// The folder of a profile that went takes nothing, so its record is kept in the files of the icebath folder
		r.file(own, name, s).Write(masked)
	}
	if shown {
		r.console.WriteLevel(level, masked)
	}
}

// Profile a record belongs to: the one it names when this computer has it; else, in a process that works on one profile, that one; none
// for a record of icebath server that names none or one of another computer. Named says the record names one, so none is added to it
func (r *router) profileOf(field string, s *settings) (profile string, named bool) {
	switch {
	case field != "" && r.logs.config.Exists(field):
		profile, named = field, true
	case field != "":
		return "", true
	case !r.serving:
		profile = s.profile
	}
	if profile != "" {
		r.mu.Lock()
		r.seen[profile] = time.Now()
		r.mu.Unlock()
	}
	return profile, named
}

// Profile whose files take a record of the profile: none while its folder is about to move
func (r *router) where(profile string) string {
	if profile == "" {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if at, ok := r.held[profile]; ok && time.Since(at) < holdFor {
		return ""
	}
	return profile
}

// Names of the files in a logs folder a record of the level and caller goes to: every record from the level the settings set, warnings
// and errors apart, and those of each part named from info up when its caller is in a folder of the part's name
func targets(level zerolog.Level, caller string, s *settings) []string {
	var out []string
	if level >= s.level {
		out = append(out, Main)
	}
	if level >= zerolog.WarnLevel && level < zerolog.NoLevel {
		out = append(out, Errors)
	}
	if level >= zerolog.InfoLevel {
		for _, part := range s.apart {
			if In(caller, part) {
				out = append(out, part+".log")
			}
		}
	}
	return out
}

// Whether the place in the code a record was written from is in a folder of the name, such as gateway for the gateway host and the gateway
// part of every chat app
func In(caller, name string) bool {
	if caller == "" || name == "" {
		return false
	}
	file, _, _ := strings.Cut(caller, ":")
	return slices.Contains(strings.Split(path.Dir(file), "/"), name)
}

// Part of icebath a record was written from, by the place in the code its caller names: the plugin, the core host or the package of the
// program, the package for code of others; empty for a record that names none
func Component(caller string) string {
	file, _, _ := strings.Cut(caller, ":")
	if file == "" {
		return ""
	}
	parts := strings.Split(path.Dir(file), "/")
	switch {
	case len(parts) >= 5 && parts[0] == "internal" && parts[1] == "plugins" && parts[2] == "defaults":
		return parts[4]
	case len(parts) >= 2 && (parts[0] == "internal" || parts[0] == "pkg" || parts[0] == "cmd"):
		return parts[1]
	}
	return parts[len(parts)-1]
}

// The log file at the path made of the folder and name, opened with the first record
func (r *router) file(dir, name string, s *settings) *logx.File {
	at := filepath.Join(dir, name)
	r.mu.Lock()
	defer r.mu.Unlock()
	if file, ok := r.files[at]; ok {
		return file
	}
	file := logx.NewFile(at, s.size, s.keep)
	r.files[at] = file
	return file
}

// The record with every value the profile keeps as a secret masked by its ends wherever it stands, and every value the vault filled for
// the profile taken out
func (r *router) secret(profile string, record []byte) []byte {
	r.mu.Lock()
	values := r.secrets[profile]
	r.mu.Unlock()
	text := string(record)
	if len(values) == 0 && redact.Filled(profile, text) == text {
		return record
	}
	masked, _ := logx.Rewrite(record, func(text string) string {
		text = redact.Filled(profile, text)
		for _, value := range values {
			text = strings.ReplaceAll(text, value, redact.Ends(value))
		}
		return text
	})
	return masked
}

// The record with a field of text added at its end
func with(record []byte, name, value string) []byte {
	end := bytes.LastIndexByte(record, '}')
	if end < 1 {
		return record
	}
	field := strconv.Quote(name) + ":" + strconv.Quote(value)
	if before := bytes.TrimSpace(record[:end]); len(before) > 0 && before[len(before)-1] != '{' {
		field = "," + field
	}
	return slices.Concat(record[:end], []byte(field), record[end:])
}

// Reads again the values each profile written for lately keeps as secrets, outside the lock, since reading them may write a record
func (r *router) learn() {
	r.logs.mu.Lock()
	known := r.logs.known
	r.logs.mu.Unlock()
	if known == nil {
		return
	}
	r.mu.Lock()
	var profiles []string
	for profile, at := range r.seen {
		if time.Since(at) > seenFor {
			delete(r.seen, profile)
			delete(r.secrets, profile)
			continue
		}
		profiles = append(profiles, profile)
	}
	r.mu.Unlock()
	for _, profile := range profiles {
		var values []string
		for _, value := range known(r.logs.config.In(profile)) {
			if value = strings.TrimSpace(value); utf8.RuneCountInString(value) >= knownLeast && !slices.Contains(values, value) {
				values = append(values, value)
			}
		}
		slices.SortStableFunc(values, func(a, b string) int { return utf8.RuneCountInString(b) - utf8.RuneCountInString(a) })
		r.mu.Lock()
		r.secrets[profile] = values
		r.mu.Unlock()
	}
}

// Lets go of the files of the profile, its records going to the files of the icebath folder while its folder moves
func (r *router) hold(profile string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.held[profile] = time.Now()
	r.closeIn(r.logs.FolderOf(profile))
}

// The profile moved to its new name, whose files take its records from now on
func (r *router) moved(old, renamed string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.held, old)
	r.closeIn(r.logs.FolderOf(old))
	if values, ok := r.secrets[old]; ok {
		r.secrets[renamed] = values
		delete(r.secrets, old)
	}
}

// The profile went, and its files with it
func (r *router) forget(profile string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.held, profile)
	delete(r.secrets, profile)
	delete(r.seen, profile)
	r.closeIn(r.logs.FolderOf(profile))
}

// Closes the files open in the folder and forgets them. Called holding the lock
func (r *router) closeIn(dir string) {
	for at, file := range r.files {
		if filepath.Dir(at) == dir {
			file.Close()
			delete(r.files, at)
		}
	}
}

// Files whose writes fail, by path, with why and since when
func (r *router) failing() map[string]Failure {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]Failure{}
	for at, file := range r.files {
		if err, since := file.Failed(); err != nil {
			out[at] = Failure{Err: err, Since: since}
		}
	}
	return out
}

// Closes every file open
func (r *router) close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var errs []error
	for at, file := range r.files {
		errs = append(errs, file.Close())
		delete(r.files, at)
	}
	return errors.Join(errs...)
}
