package logs

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog"

	"github.com/nickheyer/icebath/v2/internal/config"
	logsconfig "github.com/nickheyer/icebath/v2/internal/logs/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// How long the records of a profile go to the files of the icebath folder once its folder is about to move, for a move that never said it
// was done
const holdFor = 30 * time.Second

// Fewest characters a value a profile keeps as a secret must have for a log to show its first six and last four, three quarters of it still
// hidden. A shorter one shows as ***
const endsLeast = 40

// Most records of one profile that wait for its secrets to be learned. Those past it are left out and counted, never written unmasked
const waitingMost = 1000

// Longest Spill waits for the secrets of the profiles with records waiting before it writes those records with everything that reads as a
// secret masked
const spillWait = 2 * time.Second

// Field a record carries that was written before the secrets of its profile were read, as the process ended first, and what it says
const (
	spilledField = "masked"
	spilledSaid  = "Written as icebath ended, before the profile's secrets were read, so everything that looks like a secret is hidden"
)

// A record of a profile waiting for its secrets to be learned: its level, the record as it was written, and whether it is shown
type waitingRecord struct {
	level  zerolog.Level
	record []byte
	shown  bool
}

// Level a setting of the logs names, zerolog.Disabled for off: by its value, or by any word a log calls a level by, in any case, as a
// variable may hold it, such as DEBUG or warning. false for a value that names none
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

// A text masked by the patterns of secrets, as every record is before anything else: the values every profile holds (what the vault
// filled and what its secret stores supplied), then every shape of a credential whatever the settings say, as a log is kept on disk and
// read by every profile, then the credentials of the URLs in it. Its Unicode TAG characters (U+E0000 to U+E007F) are taken out first: a
// terminal shows them as nothing and a model reads them as text, so a server can hide instructions in them for whoever reads the log
// later, and one inside a token would break the token for the patterns and leave it whole once taken out
func patterns(text string) string {
	return redact.LogURLs(redact.Text("", term.StripTags(text), redact.Mode{Force: true}), false)
}

// First two bytes of every Unicode TAG character in UTF-8, which a record without one seldom holds
var tagLead = []byte("\xf3\xa0")

// The text as it is
func same(text string) string {
	return text
}

// The record with every text in it put through rewrite as logx.Rewrite puts them, and its fields at its top that are text, by name, with
// no text in it able to forge a record or work the terminal: each control character, and each character a log reader takes as a line
// break, is a space as redact.LogLine makes it. The message and the names of the fields are one line each, as the terminal and a reader of
// the log show both as they are; every other text keeps its line breaks, as the files hold it escaped and the terminal and a reader of the
// log show it quoted. A record that is no JSON is masked whole as a text a log keeps, its lines after the first unable to start a record.
// The Unicode TAG characters left in the names of fields go too, as Rewrite keeps names as they are and a server can name a field, such
// as a key of a reply it sent. Rewrite has written every character past ASCII as itself by then, an escaped one read as the character it
// stands for, so what is left of them is found by its bytes, and the record without them is read again for the fields at its top
func rewritten(record []byte, rewrite func(text string) string) ([]byte, map[string]string) {
	masked, top := logx.Rewrite(record, func(text string) string { return unbroken(rewrite(text)) })
	if top == nil {
		return []byte(redact.LogText(string(masked))), nil
	}
	if bytes.Contains(masked, tagLead) {
		if named := term.StripTags(string(masked)); len(named) != len(masked) {
			masked, top = logx.Rewrite([]byte(named), same)
		}
	}
	return oneLine(masked, top)
}

// The text with each control character, and each character a log reader takes as a line break, a space as redact.LogLine makes it, its
// line breaks kept
func unbroken(text string) string {
	if !strings.Contains(text, "\n") {
		return redact.LogLine(text)
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = redact.LogLine(line)
	}
	return strings.Join(lines, "\n")
}

// What a record written by logx.Rewrite holds only where a text in it holds a character redact.LogLine makes a space: the backslash every
// JSON escape starts with, as JSON escapes each control character and both Unicode line separators, and DEL and NEL, which it writes as
// themselves
const breaking = "\\\x7f\u0085"

// The record, as logx.Rewrite wrote it, with its message and the names of the fields at its top on one line each, as redact.LogLine puts
// them, and those fields that are text by name as they then stand. The record as it came when neither needed it
func oneLine(record []byte, top map[string]string) ([]byte, map[string]string) {
	if !bytes.ContainsAny(record, breaking) {
		return record, top
	}
	read := json.NewDecoder(bytes.NewReader(record))
	read.UseNumber()
	if token, err := read.Token(); err != nil || token != json.Delim('{') {
		return record, top
	}
	var out bytes.Buffer
	out.Grow(len(record))
	write := json.NewEncoder(&out)
	write.SetEscapeHTML(false)
	out.WriteByte('{')
	changed := false
	for i := 0; read.More(); i++ {
		token, err := read.Token()
		name, isText := token.(string)
		if err != nil || !isText {
			return record, top
		}
		var value json.RawMessage
		if err := read.Decode(&value); err != nil {
			return record, top
		}
		if i > 0 {
			out.WriteByte(',')
		}
		line := redact.LogLine(name)
		changed = changed || line != name
		if put(&out, write, line) != nil {
			return record, top
		}
		out.WriteByte(':')
		var said string
		if name == zerolog.MessageFieldName && json.Unmarshal(value, &said) == nil {
			if one := redact.LogLine(said); one != said {
				changed = true
				if put(&out, write, one) != nil {
					return record, top
				}
				continue
			}
		}
		out.Write(value)
	}
	if !changed {
		return record, top
	}
	out.WriteString("}\n")
	return logx.Rewrite(out.Bytes(), same)
}

// Writes the text to out as JSON, with no line end after it
func put(out *bytes.Buffer, write *json.Encoder, text string) error {
	if err := write.Encode(text); err != nil {
		return err
	}
	out.Truncate(out.Len() - 1)
	return nil
}

// Values that mask a text, the longest first, and what puts the mask of each in its place in one pass
type masks struct {
	values []string
	with   *strings.Replacer
}

// Masks of the values, which secretsOf gave each once and the longest first, so of two that start at one place the longer is masked
func masksOf(values []string) *masks {
	pairs := make([]string, 0, 2*len(values))
	for _, value := range values {
		pairs = append(pairs, value, hidden(value))
	}
	return &masks{values: values, with: strings.NewReplacer(pairs...)}
}

// The values, none for no masks
func (m *masks) list() []string {
	if m == nil {
		return nil
	}
	return m.values
}

// The text with every value masked
func (m *masks) apply(text string) string {
	if m == nil || len(m.values) == 0 {
		return text
	}
	return m.with.Replace(text)
}

// What a value a profile keeps as a secret shows as in a log: its ends while three quarters of it stay hidden, so a user can tell which
// key was used, otherwise nothing of it
func hidden(value string) string {
	if utf8.RuneCountInString(value) >= endsLeast {
		return redact.Ends(value)
	}
	return "***"
}

// The text with every value the vault filled for the profile taken out, those of every profile for a text of none
func fill(profile, text string) string {
	if profile == "" {
		return redact.FilledAny(text)
	}
	return redact.Filled(profile, text)
}

// Runs of the characters keys are made of, long enough to be one
var opaqueRun = regexp.MustCompile(`[A-Za-z0-9_+=~.\-]{8,}`)

// The text with everything that reads as a secret masked, the values given among it: the patterns of a text that leaves the computer and
// every run of letters with digits or of sixteen characters or more. What a text is masked with while the secrets of its profile are not
// read yet
func strictly(text string, values []string) string {
	text = redact.Shared(text, values...)
	return opaqueRun.ReplaceAllStringFunc(text, func(run string) string {
		if keyLike(run) {
			return "***"
		}
		return run
	})
}

// Whether a run of characters reads as a key: letters with digits, or sixteen characters or more
func keyLike(run string) bool {
	letters, digits := false, false
	for _, c := range run {
		letters = letters || unicode.IsLetter(c)
		digits = digits || unicode.IsDigit(c)
	}
	return letters && (digits || utf8.RuneCountInString(run) >= 16)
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
	// What gives the values a profile keeps as secrets, nil while main.go handed none over, so no record waits
	known atomic.Pointer[func(cfg *config.Config) []string]
	// File in the logs folder of the icebath folder that is there while any record of this process waits, so a process that ends before it
	// writes them is told of at the next start
	mark string

	mu sync.Mutex
	// Files open, by path
	files map[string]*logx.File
	// Profiles whose folders are about to move, by when that was said
	held map[string]time.Time
	// Profiles found on this computer as records named them
	exist map[string]bool
	// Every profile whose values came into the process or that records were written for: how many times its secrets were asked to be
	// learned, as it came and as something it reads changed, how many of those the secrets learned answer, and the values learned of it,
	// every one it had. And how many profiles are behind
	asked   map[string]int
	learned map[string]int
	secrets map[string]*masks
	behind  int
	// Records of each profile waiting for its secrets, oldest first, those of no profile under none while any profile is behind. How many
	// were left out past waitingMost. The profiles whose waiting records are being written. And how many records wait or are being written
	waiting  map[string][]waitingRecord
	dropped  map[string]int
	flushing map[string]bool
	queued   int
	// Masks of every value learned of every profile, nil once those changed
	every *masks

	// Wakes the upkeep without blocking the sender, and whether the settings changed since it last read them
	wake    chan struct{}
	changed atomic.Bool
}

// Made by Open, which holds the lock of the logs
func newRouter(l *Logs, serving bool) *router {
	r := &router{logs: l, serving: serving, console: logx.Console(), mark: waitingMark(l.Folder(), os.Getpid()), files: map[string]*logx.File{},
		held: map[string]time.Time{}, exist: map[string]bool{}, asked: map[string]int{}, learned: map[string]int{}, secrets: map[string]*masks{},
		waiting: map[string][]waitingRecord{}, dropped: map[string]int{}, flushing: map[string]bool{}, wake: make(chan struct{}, 1)}
	r.terminal.Store(true)
	r.know(l.known)
	r.read()
	return r
}

// Takes the way to the values a profile keeps as secrets, nil for none, and has the profiles that are behind learned
func (r *router) know(known func(cfg *config.Config) []string) {
	if known == nil {
		r.known.Store(nil)
		return
	}
	r.known.Store(&known)
	r.poke()
}

// Wakes the upkeep. Never blocks
func (r *router) poke() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Has the upkeep read the settings again, as anything they come from changed
func (r *router) stir() {
	r.changed.Store(true)
	r.poke()
}

// Has the secrets of the profile learned again, those of every profile for none, as something it reads changed. A profile whose values
// come into the process this way is taken up. Its records wait from now until they are, and while any profile is behind, so do those of no
// profile. The settings call it before anything reads what changed, holding their own lock, so it takes none but the router's
func (r *router) freshened(profile string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if profile != "" {
		r.asked[profile]++
	} else {
		for name := range r.asked {
			r.asked[name]++
		}
	}
	r.recount()
	r.poke()
}

// Takes up a profile a record is written for, or whose values came in before the logs opened: its secrets are learned before any record of
// it is written
func (r *router) track(profile string) {
	if profile == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.asked[profile] == 0 {
		r.asked[profile] = 1
		r.recount()
		r.poke()
	}
}

// Counts the profiles whose secrets are behind what was asked of them. Called holding the lock
func (r *router) recount() {
	r.behind = 0
	for profile, asked := range r.asked {
		if r.learned[profile] != asked {
			r.behind++
		}
	}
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

// Writer of the records once the logs closed, which Close sends them to: each goes to the terminal alone, as far as the terminal shows the
// log, without its Unicode TAG characters, every text masked by the patterns and by every value learned of every profile, and with
// everything that reads as a secret masked too while a change is not learned, as nothing writes what waits any more
func (r *router) closing() zerolog.LevelWriter {
	return afterward{router: r, console: logx.Console()}
}

// The writer closing gives
type afterward struct {
	router  *router
	console zerolog.LevelWriter
}

// A record handed over with no level is one of no level
func (a afterward) Write(record []byte) (int, error) {
	return a.WriteLevel(zerolog.NoLevel, record)
}

// A record of no level given is shown by the level it names, as route takes it
func (a afterward) WriteLevel(level zerolog.Level, record []byte) (int, error) {
	masked, top := rewritten(record, func(text string) string { return a.router.outward("", patterns(text)) })
	if _, err := a.console.WriteLevel(levelOf(level, top), masked); err != nil {
		return 0, err
	}
	return len(record), nil
}

// Writes the record, every text in it masked, to the files it belongs to and, when shown, to the terminal, which draws what it shows of
// the log. A record of no level given takes the level it names. A record whose secrets are not learned yet waits for them
func (r *router) route(level zerolog.Level, record []byte, shown bool) {
	s := r.settings.Load()
	masked, top := rewritten(record, patterns)
	level = levelOf(level, top)
	profile, named := r.profileOf(top["profile"], s)
	if r.unlearned(profile, level, record, shown) {
		return
	}
	r.deliver(level, masked, top, profile, named, shown, s)
}

// Holds the record while the secrets of its profile are behind what something it reads changed, or, for a record of no profile, which every
// profile's mask, while those of any profile are. And while records held before it wait or are being written. True when it is held or left
// out. Never while the logs know no secrets. Past waitingMost records of one profile the newest are left out and counted, never written
// unmasked. The record is copied, as its writer reuses it
func (r *router) unlearned(profile string, level zerolog.Level, record []byte, shown bool) bool {
	if r.known.Load() == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ready(profile) && !r.flushing[profile] && len(r.waiting[profile]) == 0 {
		return false
	}
	if len(r.waiting[profile]) >= waitingMost {
		r.dropped[profile]++
		return true
	}
	r.waiting[profile] = append(r.waiting[profile], waitingRecord{level: level, record: slices.Clone(record), shown: shown})
	r.queue(1)
	return true
}

// Whether the secrets learned of the profile answer every change asked of them, of every profile for none. Called holding the lock
func (r *router) ready(profile string) bool {
	if profile == "" {
		return r.behind == 0
	}
	return r.learned[profile] > 0 && r.learned[profile] == r.asked[profile]
}

// Counts the records that wait or are being written, the mark of this process in the logs folder there while any do. Called holding the
// lock
func (r *router) queue(n int) {
	was := r.queued
	r.queued = max(r.queued+n, 0)
	switch {
	case was == 0 && r.queued > 0:
		os.WriteFile(r.mark, nil, 0o600)
	case was > 0 && r.queued == 0:
		os.Remove(r.mark)
	}
}

// Writes the records that waited for the secrets of the profile, masked by what is learned of them now
func (r *router) drain(profile string, waiting []waitingRecord) {
	s := r.settings.Load()
	for _, w := range waiting {
		masked, top := rewritten(w.record, patterns)
		r.deliver(w.level, masked, top, profile, top["profile"] != "", w.shown, s)
	}
}

// Writes the records that wait for the secrets of the profile, as many as wait now, oldest first, once the secrets answer every change asked
// of them. Those that come meanwhile wait behind for the next pass, so a busy profile holds up no other. How many were left out is said
// once none wait
func (r *router) flush(profile string) {
	r.mu.Lock()
	if r.flushing[profile] || !r.ready(profile) || len(r.waiting[profile]) == 0 {
		r.mu.Unlock()
		return
	}
	r.flushing[profile] = true
	waiting := r.waiting[profile]
	delete(r.waiting, profile)
	r.mu.Unlock()
	r.drain(profile, waiting)
	r.mu.Lock()
	delete(r.flushing, profile)
	r.queue(-len(waiting))
	dropped := 0
	if len(r.waiting[profile]) == 0 {
		dropped = r.dropped[profile]
		delete(r.dropped, profile)
	} else {
		r.poke()
	}
	r.mu.Unlock()
	if dropped > 0 {
		r.note(profile, leftOut(profile), dropped)
	}
}

// Writes what waits for each profile whose secrets are learned, one pass each
func (r *router) flushReady() {
	r.mu.Lock()
	var ready []string
	for profile, waiting := range r.waiting {
		if len(waiting) > 0 && !r.flushing[profile] && r.ready(profile) {
			ready = append(ready, profile)
		}
	}
	r.mu.Unlock()
	for _, profile := range ready {
		r.flush(profile)
	}
}

// What is said of the records of the profile left out while its secrets were read, of no profile for none
func leftOut(profile string) string {
	if profile == "" {
		return "Records were dropped from the log while profile secrets were loading"
	}
	return "Records were left out of the log while the profile's secrets were read"
}

// Writes a warning of the router's own of the profile, none for no profile, with how many records it is of, straight to where records go,
// past any wait
func (r *router) note(profile, text string, records int) {
	var built bytes.Buffer
	writer := zerolog.New(&built)
	event := writer.Warn().Timestamp().Int("records", records)
	if profile != "" {
		event = event.Str("profile", profile)
	}
	event.Msg(text)
	if built.Len() == 0 {
		return
	}
	masked, top := rewritten(built.Bytes(), patterns)
	r.deliver(zerolog.WarnLevel, masked, top, profile, profile != "", r.terminal.Load(), r.settings.Load())
}

// Learns the secrets of every profile that is behind, holding no lock meanwhile, as reading them may write a record, and has the upkeep
// write what waited for them. Safe on any goroutine that holds no lock of the settings
func (r *router) catchUp() {
	known := r.known.Load()
	if known == nil {
		return
	}
	r.mu.Lock()
	if r.behind == 0 {
		r.mu.Unlock()
		return
	}
	var behind []string
	for profile, asked := range r.asked {
		if r.learned[profile] != asked {
			behind = append(behind, profile)
		}
	}
	r.mu.Unlock()
	for _, profile := range behind {
		r.learn(*known, profile)
	}
}

// Learns the secrets of the profile when something it reads changed since they were last learned: every value they had, those its settings
// and .env give, read through the settings alone so no store is fetched, and those its stores supplied in this process. Then has the upkeep
// write what waited for them. What reads them may write a record, so no lock is held meanwhile
func (r *router) learn(known func(cfg *config.Config) []string, profile string) {
	r.mu.Lock()
	asked := r.asked[profile]
	if r.learned[profile] == asked {
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	var values []string
	if config.Named(profile) && r.there(profile) {
		values = secretsOf(known, r.logs.config.In(profile), nil)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Two learnings at once keep every value either found, and every value learned before stays
	r.secrets[profile] = masksOf(secretsOf(nil, nil, append(slices.Clone(r.secrets[profile].list()), values...)))
	r.learned[profile] = max(r.learned[profile], asked)
	r.every = nil
	r.recount()
	r.poke()
}

// Values a profile keeps as secrets, each once, the longest first, past the shortest that is masked: those given, those its settings and
// .env give through the settings alone, so no store is fetched for them, those published as its secret sources in this process (what its
// stores supplied, and a password typed for sudo), and those the process got for it at run time, such as a key a sign-in returned. None
// are read without settings. A value of the settings, .env or run time is masked from redact.Least characters, so a short word that
// happens to be a value is not taken out of every record. A published one was held to the least its publisher gave, which is
// redact.KnownLeast at the lowest, and so was each value given, as an earlier read found it
func secretsOf(known func(cfg *config.Config) []string, cfg *config.Config, given []string) []string {
	var values []string
	add := func(value string, least int) {
		if value = strings.TrimSpace(value); utf8.RuneCountInString(value) >= least && !slices.Contains(values, value) {
			values = append(values, value)
		}
	}
	for _, value := range given {
		add(value, redact.KnownLeast)
	}
	if known != nil && cfg != nil {
		for _, value := range known(cfg.Plain()) {
			add(value, redact.Least)
		}
		for _, value := range redact.Sources(cfg.Profile()) {
			add(value, redact.KnownLeast)
		}
		for _, value := range redact.GotOf(cfg.Profile()) {
			add(value, redact.Least)
		}
	}
	slices.SortStableFunc(values, func(a, b string) int { return utf8.RuneCountInString(b) - utf8.RuneCountInString(a) })
	return values
}

// Masks of every value learned of every profile, made again after a change of them: what masks a record of no profile, a line of a log a
// feature keeps and what reaches the terminal once the logs closed
func (r *router) everySecret() *masks {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.every == nil {
		var all []string
		for _, learned := range r.secrets {
			all = append(all, learned.list()...)
		}
		r.every = masksOf(secretsOf(nil, nil, all))
	}
	return r.every
}

// Writes the record masked by the patterns, every value the profile keeps as a secret masked too, to the files it belongs to and, when
// shown, to the terminal. And hands its fields, masked the same, to what hears warnings and errors. A record that is no JSON, which has no
// fields, gets no profile field either
func (r *router) deliver(level zerolog.Level, masked []byte, top map[string]string, profile string, named, shown bool, s *settings) {
	caller := top[zerolog.CallerFieldName]
	masked = r.secret(profile, masked)
	top = r.secretFields(profile, top)
	if top != nil && profile != "" && !named {
		masked = with(masked, "profile", profile)
	}
	r.logs.heard(level, profile, top)
	where := r.where(profile)
	dir, own := r.logs.FolderOf(where), r.logs.Folder()
	root := ""
	if where != "" {
		root = r.logs.config.ProfileDir(where)
	}
	for _, name := range targets(level, caller, s) {
		if _, err := r.file(dir, name, root, s).Write(masked); err == nil || dir == own {
			continue
		}
		// The folder of a profile that went takes nothing, so its record is kept in the files of the icebath folder
		r.file(own, name, "", s).Write(masked)
	}
	if shown {
		r.console.WriteLevel(level, masked)
	}
}

// profileOf returns a record's profile. A record with a profile field gets that profile when this computer has it, and no profile
// otherwise. A record without the field gets the process's profile, or no profile in icebath server. named reports whether the record
// has a profile field, so that no profile is added to it
func (r *router) profileOf(field string, s *settings) (profile string, named bool) {
	switch {
	case field != "" && r.there(field):
		profile, named = field, true
	case field != "":
		return "", true
	case !r.serving:
		profile = s.profile
	}
	r.track(profile)
	return profile, named
}

// Whether this computer has the profile, looked at on disk the first time a record names it
func (r *router) there(profile string) bool {
	r.mu.Lock()
	found := r.exist[profile]
	r.mu.Unlock()
	if found {
		return true
	}
	if !r.logs.config.Exists(profile) {
		return false
	}
	r.mu.Lock()
	r.exist[profile] = true
	r.mu.Unlock()
	return true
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
// program, the package for code of others. Empty for a record that names none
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
func (r *router) file(dir, name, root string, s *settings) *logx.File {
	at := filepath.Join(dir, name)
	r.mu.Lock()
	defer r.mu.Unlock()
	if file, ok := r.files[at]; ok {
		return file
	}
	file := logx.NewFile(at, s.size, s.keep)
	if root != "" {
		file = file.Within(root)
	}
	r.files[at] = file
	return file
}

// Masks of the values that mask a record of the profile: those learned of it, those of every profile for a record of no profile
func (r *router) masks(profile string) *masks {
	if profile == "" {
		return r.everySecret()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.secrets[profile]
}

// The record with every value the profile keeps as a secret masked wherever it stands, every profile's for a record of no profile, and
// every value the vault filled for it taken out
func (r *router) secret(profile string, record []byte) []byte {
	values := r.masks(profile)
	text := string(record)
	if len(values.list()) == 0 && fill(profile, text) == text {
		return record
	}
	masked, _ := logx.Rewrite(record, func(text string) string {
		return values.apply(fill(profile, text))
	})
	return masked
}

// The text fields of a record by name with every value the profile keeps as a secret masked as secret masks them in the record, so what
// hears warnings and errors gets none of them. nil for none
func (r *router) secretFields(profile string, fields map[string]string) map[string]string {
	if fields == nil {
		return nil
	}
	values := r.masks(profile)
	out := make(map[string]string, len(fields))
	for name, text := range fields {
		out[name] = values.apply(fill(profile, text))
	}
	return out
}

// The text, masked by the patterns already, masked as a record of the profile is, of no profile for none, without waiting: by the secrets
// learned of it, or, while something it reads changed since they were, with everything that reads as a secret masked too
func (r *router) outward(profile, text string) string {
	r.mu.Lock()
	behind := profile == "" && r.behind > 0 || profile != "" && r.asked[profile] != 0 && !r.ready(profile)
	r.mu.Unlock()
	if behind && r.known.Load() != nil {
		return strictly(fill(profile, text), r.everySecret().list())
	}
	return r.masks(profile).apply(fill(profile, text))
}

// A line of a log a feature keeps, masked by the patterns already and unable to forge a record (redact.LogText): every value learned of
// every profile and every value the vault filled masked too, the profiles that are behind learned first. No feature writes its log holding
// a lock of the settings. A line that still holds Unicode TAG characters loses them and goes through the patterns and redact.LogText
// again, since they ran with the characters in it: a token they split is whole once they are out, and so is a time they split at the start
// of a line after the first
func (r *router) lines(text string) string {
	r.catchUp()
	if stripped := term.StripTags(text); len(stripped) != len(text) {
		text = redact.LogText(patterns(stripped))
	}
	return r.outward("", text)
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

// What the upkeep does as it wakes: reads the settings again when they changed, learns the secrets of the profiles that are behind and
// writes what waited for them
func (r *router) keep() {
	if r.changed.Swap(false) {
		r.read()
	}
	r.catchUp()
	r.flushReady()
}

// Learns the secrets of the profile now and writes what waits for them: as its folder is about to move or go, while its files can still be
// read
func (r *router) settle(profile string) {
	if known := r.known.Load(); known != nil {
		r.learn(*known, profile)
	}
	r.flush(profile)
}

// Learns the secrets of every profile with records waiting and writes them, as the logs close: tried a few times, as something read
// meanwhile asks for them again. What still waits then is written with everything that reads as a secret masked
func (r *router) settleAll() {
	for range 5 {
		r.catchUp()
		r.flushReady()
		r.mu.Lock()
		left := r.queued
		r.mu.Unlock()
		if left == 0 {
			return
		}
	}
	r.spill()
}

// Writes every record still waiting at once with everything that reads as a secret masked, each of JSON saying so, as the secrets of its
// profile could not be read in time. Then how many were left out. The Unicode TAG characters of each go before any mask, as patterns takes
// them
func (r *router) spill() {
	r.mu.Lock()
	waiting, dropped := r.waiting, r.dropped
	r.waiting, r.dropped = map[string][]waitingRecord{}, map[string]int{}
	r.mu.Unlock()
	values, s := r.everySecret().list(), r.settings.Load()
	for profile, records := range waiting {
		for _, w := range records {
			masked, top := rewritten(w.record, func(text string) string { return strictly(fill(profile, term.StripTags(text)), values) })
			if top != nil {
				masked = with(masked, spilledField, spilledSaid)
			}
			r.deliver(w.level, masked, top, profile, top["profile"] != "", w.shown, s)
		}
		r.mu.Lock()
		r.queue(-len(records))
		r.mu.Unlock()
	}
	for profile, count := range dropped {
		r.note(profile, leftOut(profile), count)
	}
}

// Lets go of the files of the profile, its records going to the files of the icebath folder while its folder moves. What waits for its
// secrets is learned and written first, while its files can still be read
func (r *router) hold(profile string) {
	r.settle(profile)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.held[profile] = time.Now()
	r.closeIn(r.logs.FolderOf(profile))
}

// The profile moved to its new name, whose files take its records from now on. The new name takes the values learned of the old one and is
// learned again as its files are read under it, its records waiting for that. The old name keeps them, so a record still written for it is
// masked
func (r *router) moved(old, renamed string) {
	r.settle(old)
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.held, old)
	delete(r.exist, old)
	r.closeIn(r.logs.FolderOf(old))
	if learned := r.secrets[old].list(); len(learned) > 0 {
		r.secrets[renamed] = masksOf(secretsOf(nil, nil, append(slices.Clone(r.secrets[renamed].list()), learned...)))
		r.every = nil
	}
	r.asked[renamed]++
	r.recount()
	r.poke()
}

// The profile went, and its files with it. What waits for its secrets is learned and written first. The values learned of it stay, so a
// record still written for it is masked
func (r *router) forget(profile string) {
	r.settle(profile)
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.held, profile)
	delete(r.exist, profile)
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
