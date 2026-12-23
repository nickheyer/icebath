package logs

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog"

	"github.com/lotekrelay/icebath/v2/internal/config"
	logsconfig "github.com/lotekrelay/icebath/v2/internal/logs/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/logx"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
)

// holdFor bounds how long a profile's logs route to the shared logs directory while the profile directory moves.
const holdFor = 30 * time.Second

// endsLeast is the minimum secret length in runes required to display prefix/suffix ends, with shorter secrets replaced by ***.
const endsLeast = 40

// waitingMost caps queued log records per profile pending secret loading, dropping and counting excess records.
const waitingMost = 1000

// waitingDeep is the queue depth for one profile at which the router starts the background upkeep, so records that pile up before
// anything asked for it get their secrets learned and are written before the queue reaches waitingMost.
const waitingDeep = waitingMost / 2

// spillWait caps how long Spill waits for pending profile secret loading before writing with conservative masking.
const spillWait = 2 * time.Second

// Metadata field added to records written during shutdown before profile secrets loaded.
const (
	spilledField = "masked"
	spilledSaid  = "Written during shutdown before profile secrets loaded, so secret-like values are masked"
)

// waitingRecord buffers a log record awaiting profile secret loading.
type waitingRecord struct {
	level  zerolog.Level
	record []byte
	shown  bool
}

// leastOf parses a log level string or "off" (case-insensitive), returning false if unrecognized.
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

// kept parses the configured minimum file log level, defaulting to info.
func kept(said string) zerolog.Level {
	if level, ok := leastOf(said); ok && level != zerolog.Disabled {
		return level
	}
	return zerolog.InfoLevel
}

// showing returns the minimum level of the records the server prints to its console: the console setting when it names a level or off,
// and otherwise every record the files keep at debug or trace, and warnings and errors at any other file level.
func showing(detail, console string) zerolog.Level {
	if level, ok := leastOf(console); ok {
		return level
	}
	if level := kept(detail); level <= zerolog.DebugLevel {
		return level
	}
	return zerolog.WarnLevel
}

// Shown reports whether any or all log records are printed to the console for cfg.
func (l *Logs) Shown(cfg *config.Config) (some, all bool) {
	least := showing(cfg.GetString(logsconfig.Level), cfg.GetString(logsconfig.Console))
	return least != zerolog.Disabled, least <= kept(cfg.GetString(logsconfig.Level))
}

// levelOf resolves level from the JSON record's level field when level is zerolog.NoLevel.
func levelOf(level zerolog.Level, top map[string]string) zerolog.Level {
	if level == zerolog.NoLevel && top[zerolog.LevelFieldName] != "" {
		if said, err := zerolog.ParseLevel(top[zerolog.LevelFieldName]); err == nil {
			return said
		}
	}
	return level
}

// settings caches parsed logging configuration values to avoid taking config locks during writes.
type settings struct {
	level                zerolog.Level
	least                zerolog.Level
	size                 int64
	keep                 int
	apart                []string
	profile              string
	levelSaid, shownSaid string
}

// patterns strips Unicode TAG characters (which can split tokens or hide instructions) and masks credential patterns and URL secrets.
func patterns(text string) string {
	return redact.LogURLs(redact.Text("", safetext.StripTags(text), redact.Mode{Force: true}), false)
}

// tagLead is the UTF-8 two-byte prefix for Unicode TAG characters (U+E0000..U+E007F).
var tagLead = []byte("\xf3\xa0")

// same returns text unchanged.
func same(text string) string {
	return text
}

// rewritten applies rewrite to every string in a JSON record, strips TAG characters from field names, and sanitizes control characters
// and line breaks so records cannot forge log entries or carry escape sequences. Non-JSON lines are sanitized as plain text.
func rewritten(record []byte, rewrite func(text string) string) ([]byte, map[string]string) {
	masked, top := logx.Rewrite(record, func(text string) string { return unbroken(rewrite(text)) })
	if top == nil {
		return []byte(redact.LogText(string(masked))), nil
	}
	if bytes.Contains(masked, tagLead) {
		if named := safetext.StripTags(string(masked)); len(named) != len(masked) {
			masked, top = logx.Rewrite([]byte(named), same)
		}
	}
	return oneLine(masked, top)
}

// unbroken replaces control and line-break characters on each line via redact.LogLine while preserving newlines.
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

// breaking lists byte markers present in JSON strings containing control characters or Unicode line separators.
const breaking = "\\\x7f\u0085"

// oneLine collapses control characters and newlines in top-level field names and the message field so each JSON record stays single-line.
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

// put encodes text as JSON into out without a trailing newline.
func put(out *bytes.Buffer, write *json.Encoder, text string) error {
	if err := write.Encode(text); err != nil {
		return err
	}
	out.Truncate(out.Len() - 1)
	return nil
}

// masks replaces secret values in a single pass, sorted longest-first.
type masks struct {
	values []string
	with   *strings.Replacer
}

// masksOf builds a single-pass replacer for values (expected unique and sorted longest-first).
func masksOf(values []string) *masks {
	pairs := make([]string, 0, 2*len(values))
	for _, value := range values {
		pairs = append(pairs, value, hidden(value))
	}
	return &masks{values: values, with: strings.NewReplacer(pairs...)}
}

// list returns the masked secret values, or nil if m is nil.
func (m *masks) list() []string {
	if m == nil {
		return nil
	}
	return m.values
}

// apply replaces known secret values in text.
func (m *masks) apply(text string) string {
	if m == nil || len(m.values) == 0 {
		return text
	}
	return m.with.Replace(text)
}

// hidden masks value using end characters if >= endsLeast runes, or *** otherwise.
func hidden(value string) string {
	if utf8.RuneCountInString(value) >= endsLeast {
		return redact.Ends(value)
	}
	return "***"
}

// fill redacts vault-filled secrets for profile, or across all profiles if empty.
func fill(profile, text string) string {
	if profile == "" {
		return redact.FilledAny(text)
	}
	return redact.Filled(profile, text)
}

// opaqueRun matches token-like runs of credential characters.
var opaqueRun = lazyRegexp(`[A-Za-z0-9_+=~.\-]{8,}`)

// strictly applies outward redaction plus conservative masking of key-like runs while profile secrets are still loading.
func strictly(text string, values []string) string {
	text = redact.Shared(text, values...)
	return opaqueRun().ReplaceAllStringFunc(text, func(run string) string {
		if keyLike(run) {
			return "***"
		}
		return run
	})
}

// keyLike reports whether run contains letters with digits or has at least 16 runes.
func keyLike(run string) bool {
	letters, digits := false, false
	for _, c := range run {
		letters = letters || unicode.IsLetter(c)
		digits = digits || unicode.IsDigit(c)
	}
	return letters && (digits || utf8.RuneCountInString(run) >= 16)
}

// router masks, buffers until secrets load, and routes log records to profile files, shared files, and the console.
type router struct {
	logs *Logs
	// out prints records on the console, and console is set while a record may reach it, which it may not while a Quiet holds
	out      zerolog.LevelWriter
	console  atomic.Bool
	settings atomic.Pointer[settings]
	known    atomic.Pointer[func(cfg *config.Config) []string]
	mark     string

	mu       sync.Mutex
	files    map[string]*logx.File
	held     map[string]time.Time
	exist    map[string]bool
	asked    map[string]int
	learned  map[string]int
	secrets  map[string]*masks
	behind   int
	waiting  map[string][]waitingRecord
	dropped  map[string]int
	flushing map[string]bool
	queued   int
	every    *masks

	wake    chan struct{}
	changed atomic.Bool
}

// newRouter creates an active log router, silent on the console while a Quiet of l holds. Callers must hold l.mu.
func newRouter(l *Logs) *router {
	r := &router{logs: l, out: logx.Console(), mark: waitingMark(l.Folder(), os.Getpid()), files: map[string]*logx.File{},
		held: map[string]time.Time{}, exist: map[string]bool{}, asked: map[string]int{}, learned: map[string]int{}, secrets: map[string]*masks{},
		waiting: map[string][]waitingRecord{}, dropped: map[string]int{}, flushing: map[string]bool{}, wake: make(chan struct{}, 1)}
	r.console.Store(l.quiet.Load() == 0)
	r.know(l.known)
	r.read()
	return r
}

// know sets the profile secret lookup callback and schedules learning for pending profiles.
func (r *router) know(known func(cfg *config.Config) []string) {
	if known == nil {
		r.known.Store(nil)
		return
	}
	r.known.Store(&known)
	r.poke()
}

// poke wakes the upkeep goroutine without blocking.
func (r *router) poke() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// stir signals the upkeep goroutine to reload logging settings.
func (r *router) stir() {
	r.changed.Store(true)
	r.poke()
}

// freshened marks a profile (or all tracked profiles if empty) for secret re-learning after config or secret updates.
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

// track ensures profile has an initial secret-learning request queued.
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

// recount updates r.behind under r.mu.
func (r *router) recount() {
	r.behind = 0
	for profile, asked := range r.asked {
		if r.learned[profile] != asked {
			r.behind++
		}
	}
}

// read reloads logging settings and updates active file limits and log levels.
func (r *router) read() {
	cfg := r.logs.config
	now := &settings{size: int64(cfg.GetInt(logsconfig.MaxSize)), keep: max(cfg.GetInt(logsconfig.Backups), 0),
		levelSaid: cfg.GetString(logsconfig.Level), shownSaid: cfg.GetString(logsconfig.Console), profile: cfg.Profile()}
	now.level = kept(now.levelSaid)
	for _, part := range cfg.GetStringSlice(logsconfig.Apart) {
		if part = strings.ToLower(strings.TrimSpace(part)); part != "" && !strings.ContainsAny(part, `/\.`) && !slices.Contains(now.apart, part) {
			now.apart = append(now.apart, part)
		}
	}
	// Ensure global level passes warnings for errors.log and info for component logs.
	now.least = min(now.level, zerolog.WarnLevel)
	if len(now.apart) > 0 {
		now.least = min(now.least, zerolog.InfoLevel)
	}
	was := r.settings.Swap(now)
	if was == nil || was.least != now.least {
		logx.SetLevel(now.least)
	}
	// The console threshold follows the Console setting and, when that is Auto, the Level setting.
	if was == nil || was.shownSaid != now.shownSaid || was.levelSaid != now.levelSaid {
		logx.Show(showing(now.levelSaid, now.shownSaid))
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
	r.route(level, record, r.console.Load())
	return len(record), nil
}

// take installs r as logx.Out's target, replays buffered startup records, and returns a restore callback.
func (r *router) take() (back func()) {
	back = logx.Out().Route(r)
	for _, record := range logx.Out().Held() {
		r.replay(record)
	}
	return back
}

// replay routes a buffered pre-open record to the console as well unless a Quiet holds it.
func (r *router) replay(record []byte) {
	r.route(zerolog.NoLevel, record, r.console.Load())
}

// closing returns a console-only writer used after file logging closes during shutdown.
func (r *router) closing() zerolog.LevelWriter {
	return afterward{router: r, console: logx.Console()}
}

// afterward writes masked records to the console after file logs close.
type afterward struct {
	router  *router
	console zerolog.LevelWriter
}

func (a afterward) Write(record []byte) (int, error) {
	return a.WriteLevel(zerolog.NoLevel, record)
}

func (a afterward) WriteLevel(level zerolog.Level, record []byte) (int, error) {
	masked, top := rewritten(record, func(text string) string { return a.router.outward("", patterns(text)) })
	if _, err := a.console.WriteLevel(levelOf(level, top), masked); err != nil {
		return 0, err
	}
	return len(record), nil
}

// route masks and dispatches record, queuing it if the target profile's secrets are still pending.
func (r *router) route(level zerolog.Level, record []byte, shown bool) {
	s := r.settings.Load()
	masked, top := rewritten(record, patterns)
	level = levelOf(level, top)
	profile, named := r.profileOf(top["profile"])
	if r.unlearned(profile, level, record, shown) {
		return
	}
	r.deliver(level, masked, top, profile, named, shown, s)
}

// unlearned queues record while profile secrets are pending or flushing, dropping excess entries past waitingMost.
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
	if len(r.waiting[profile]) == waitingDeep {
		r.logs.Upkeep()
	}
	return true
}

// ready reports whether profile secrets (or all tracked profiles if empty) are up to date. Callers must hold r.mu.
func (r *router) ready(profile string) bool {
	if profile == "" {
		return r.behind == 0
	}
	return r.learned[profile] > 0 && r.learned[profile] == r.asked[profile]
}

// queue adjusts the queued record count and maintains the waiting marker file. Callers must hold r.mu.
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

// drain delivers queued records for profile after its secrets have been learned.
func (r *router) drain(profile string, waiting []waitingRecord) {
	s := r.settings.Load()
	for _, w := range waiting {
		masked, top := rewritten(w.record, patterns)
		r.deliver(w.level, masked, top, profile, top["profile"] != "", w.shown, s)
	}
}

// flush drains queued records for profile once its secrets are ready and logs any dropped record count.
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

// flushReady drains queued records for all profiles with ready secrets.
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

// leftOut returns the warning message for dropped log records.
func leftOut(profile string) string {
	if profile == "" {
		return "Dropped log records while profile secrets were loading"
	}
	return "Dropped log records while reading profile secrets"
}

// note writes a router-generated warning record directly, bypassing the wait queue.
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
	r.deliver(zerolog.WarnLevel, masked, top, profile, profile != "", r.console.Load(), r.settings.Load())
}

// catchUp learns pending secrets for all profiles behind on updates without holding locks during config reads.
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

// learn loads and merges secrets for profile from plain settings, published sources, and runtime secrets without holding locks during
// reads.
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
	// Merge monotonically so previously learned secrets stay masked across concurrent updates.
	r.secrets[profile] = masksOf(secretsOf(nil, nil, append(slices.Clone(r.secrets[profile].list()), values...)))
	r.learned[profile] = max(r.learned[profile], asked)
	r.every = nil
	r.recount()
	r.poke()
}

// secretsOf collects unique secret values sorted longest-first from given values, config settings, published sources, and runtime secrets.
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

// everySecret returns a combined masker across all learned profiles, rebuilding when invalidated.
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

// deliver masks profile secrets in masked and top, forwards warnings/errors to listeners, and writes to target log files, and to the
// console when shown says it was routed while the console heard records and no Quiet holds the console now.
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
		// Fall back to the shared logs folder if the profile directory is unavailable.
		r.file(own, name, "", s).Write(masked)
	}
	if shown && r.console.Load() {
		r.out.WriteLevel(level, masked)
	}
}

// profileOf determines the target profile for a record and whether the record already contains an explicit profile field. A record that
// names no profile, or one that does not exist, belongs to the server and goes to the shared logs.
func (r *router) profileOf(field string) (profile string, named bool) {
	switch {
	case field != "" && r.there(field):
		profile, named = field, true
	case field != "":
		return "", true
	}
	r.track(profile)
	return profile, named
}

// there reports whether profile exists on disk, caching positive lookups under r.mu.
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

// where returns the profile directory target for logs, or empty to route to the shared folder during a move.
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

// targets returns the log filenames within a logs directory that should receive a record of level and caller.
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

// In reports whether caller's source directory path contains a segment equal to name.
func In(caller, name string) bool {
	if caller == "" || name == "" {
		return false
	}
	file, _, _ := strings.Cut(caller, ":")
	return slices.Contains(strings.Split(path.Dir(file), "/"), name)
}

// Component extracts the plugin, internal package, or package name from a zerolog caller string.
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

// file returns or opens the logx.File for dir/name under r.mu.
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

// masks returns the secret masker for profile, or across all profiles if empty.
func (r *router) masks(profile string) *masks {
	if profile == "" {
		return r.everySecret()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.secrets[profile]
}

// secret masks learned profile secrets and vault values in record.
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

// secretFields masks learned profile secrets and vault values in a map of warning/error fields.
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

// outward masks vault values and profile secrets in text, applying strict masking if secrets are still pending.
func (r *router) outward(profile, text string) string {
	r.mu.Lock()
	behind := profile == "" && r.behind > 0 || profile != "" && r.asked[profile] != 0 && !r.ready(profile)
	r.mu.Unlock()
	if behind && r.known.Load() != nil {
		return strictly(fill(profile, text), r.everySecret().list())
	}
	return r.masks(profile).apply(fill(profile, text))
}

// lines catches up pending profile secrets, strips TAG characters (re-running pattern masking if changed), and masks outward secrets.
func (r *router) lines(text string) string {
	r.catchUp()
	if stripped := safetext.StripTags(text); len(stripped) != len(text) {
		text = redact.LogText(patterns(stripped))
	}
	return r.outward("", text)
}

// with appends a JSON string field to record.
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

// keep runs one upkeep cycle: reloads changed settings, learns pending secrets, and flushes ready queues.
func (r *router) keep() {
	if r.changed.Swap(false) {
		r.read()
	}
	r.catchUp()
	r.flushReady()
}

// settle learns secrets for profile and flushes its queued records before its directory moves or is deleted.
func (r *router) settle(profile string) {
	if known := r.known.Load(); known != nil {
		r.learn(*known, profile)
	}
	r.flush(profile)
}

// settleAll attempts to learn secrets and flush all queued records before closing, spilling any remaining records with strict masking.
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

// spill flushes all remaining queued records with strict secret masking and logs dropped record counts.
func (r *router) spill() {
	r.mu.Lock()
	waiting, dropped := r.waiting, r.dropped
	r.waiting, r.dropped = map[string][]waitingRecord{}, map[string]int{}
	r.mu.Unlock()
	values, s := r.everySecret().list(), r.settings.Load()
	for profile, records := range waiting {
		for _, w := range records {
			masked, top := rewritten(w.record, func(text string) string { return strictly(fill(profile, safetext.StripTags(text)), values) })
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

// hold flushes profile records and temporarily routes new ones to the shared folder while the profile directory moves.
func (r *router) hold(profile string) {
	r.settle(profile)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.held[profile] = time.Now()
	r.closeIn(r.logs.FolderOf(profile))
}

// moved restores log routing to renamed, copies learned secrets from old, and schedules re-learning under the new name.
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

// forget settles and closes log files for a deleted profile while retaining its learned secret masks.
func (r *router) forget(profile string) {
	r.settle(profile)
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.held, profile)
	delete(r.exist, profile)
	r.closeIn(r.logs.FolderOf(profile))
}

// closeIn closes and removes open files under dir. Callers must hold r.mu.
func (r *router) closeIn(dir string) {
	for at, file := range r.files {
		if filepath.Dir(at) == dir {
			file.Close()
			delete(r.files, at)
		}
	}
}

// failing returns write failures for open log files keyed by path.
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

// close closes all open log files.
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
