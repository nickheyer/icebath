package logs

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/rs/zerolog"
)

// Record represents a parsed log entry from either a JSON icebath log or a plain-text feature log.
type Record struct {
	// Time is the parsed entry timestamp, or zero if the line lacked one.
	Time time.Time
	// Level is the normalized log level, or empty if absent.
	Level   string
	Message string
	// Caller is the source file:line and Component is the derived package or plugin name.
	Caller, Component string
	Session, Profile  string
	// Fields stores remaining key/value fields in original order.
	Fields []Field
	// Text preserves the raw log text as stored in the file.
	Text string
}

// Field is a key/value pair from a JSON log record.
type Field struct {
	Name, Value string
}

// weights orders log levels from lowest to highest severity.
var weights = []string{"trace", "debug", "info", "warn", "error", "fatal", "panic"}

// Weight normalizes a log level alias (such as "WARNING" or "WRN") and reports whether it is recognized.
func Weight(word string) (string, bool) {
	switch strings.ToLower(strings.Trim(word, "[]:")) {
	case "trace", "trc":
		return "trace", true
	case "debug", "dbg":
		return "debug", true
	case "info", "inf":
		return "info", true
	case "warn", "warning", "wrn", "warnings":
		return "warn", true
	case "error", "err", "errors":
		return "error", true
	case "fatal", "ftl", "critical", "crit":
		return "fatal", true
	case "panic", "pnc":
		return "panic", true
	}
	return "", false
}

var (
	// stamped matches a leading timestamp, optionally bracketed.
	stamped = lazyRegexp(`^\[?(\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?)\]?\s*`)
	// weighed matches a log level token following the timestamp.
	weighed = lazyRegexp(`^\[?(TRACE|TRC|DEBUG|DBG|INFO|INF|WARNING|WARN|WRN|ERROR|ERR|CRITICAL|FATAL|FTL|PANIC|PNC)\]?(?::?\s+|:?$)`)
)

// layouts lists accepted timestamp formats. Formats without a timezone default to local time.
var layouts = []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999"}

// when parses a timestamp string, returning zero if unrecognized.
func when(text string) time.Time {
	text = strings.Replace(text, ",", ".", 1)
	for _, layout := range layouts {
		if at, err := time.ParseInLocation(layout, text, time.Local); err == nil {
			return at
		}
	}
	return time.Time{}
}

// Parse parses one log line as a JSON record or a stamped text line, returning whether the line starts a new record.
func Parse(line string) (Record, bool) {
	if record, ok := parseRecord(line); ok {
		return record, true
	}
	record := Record{Message: line, Text: line}
	rest := line
	if m := stamped().FindStringSubmatchIndex(rest); m != nil {
		record.Time = when(rest[m[2]:m[3]])
		rest = rest[m[1]:]
	}
	if m := weighed().FindStringSubmatchIndex(rest); m != nil {
		record.Level, _ = Weight(rest[m[2]:m[3]])
		rest = rest[m[1]:]
	}
	if !record.Time.IsZero() {
		record.Message = rest
	}
	return record, !record.Time.IsZero()
}

// parseRecord parses a JSON log record, returning false for non-JSON lines.
func parseRecord(line string) (Record, bool) {
	if !strings.HasPrefix(line, "{") {
		return Record{}, false
	}
	read := json.NewDecoder(strings.NewReader(line))
	read.UseNumber()
	if token, err := read.Token(); err != nil || token != json.Delim('{') {
		return Record{}, false
	}
	record := Record{Text: line}
	for read.More() {
		name, err := read.Token()
		if err != nil {
			return Record{}, false
		}
		key, _ := name.(string)
		var raw json.RawMessage
		if err := read.Decode(&raw); err != nil {
			return Record{}, false
		}
		value := string(raw)
		if strings.HasPrefix(value, `"`) {
			json.Unmarshal(raw, &value)
		}
		switch key {
		case zerolog.LevelFieldName:
			record.Level, _ = Weight(value)
		case zerolog.TimestampFieldName:
			record.Time = when(value)
		case zerolog.MessageFieldName:
			record.Message = value
		case zerolog.CallerFieldName:
			record.Caller, record.Component = value, Component(value)
		case "session":
			record.Session = value
		case "profile":
			record.Profile = value
		default:
			record.Fields = append(record.Fields, Field{Name: key, Value: value})
		}
	}
	return record, true
}

// Line formats a JSON record as a readable single-line summary, or returns raw text for plain-text logs.
func (r Record) Line() string {
	if !strings.HasPrefix(r.Text, "{") {
		return r.Text
	}
	var b strings.Builder
	if !r.Time.IsZero() {
		b.WriteString(r.Time.Local().Format(time.DateTime) + " ")
	}
	fmt.Fprintf(&b, "%-5s ", strings.ToUpper(cmp.Or(r.Level, "-")))
	if r.Session != "" {
		b.WriteString("[" + r.Session + "] ")
	}
	if r.Component != "" {
		b.WriteString(r.Component + ": ")
	}
	b.WriteString(r.Message)
	for _, field := range r.Fields {
		b.WriteString(" " + field.Name + "=" + quoted(field.Value))
	}
	if r.Profile != "" {
		b.WriteString(" profile=" + quoted(r.Profile))
	}
	return b.String()
}

// quoted wraps value in quotes if empty or containing whitespace, quotes, or '='.
func quoted(value string) string {
	if value == "" || strings.ContainsFunc(value, func(r rune) bool { return unicode.IsSpace(r) || r == '"' || r == '=' }) {
		return strconv.Quote(value)
	}
	return value
}

// Readable formats any JSON log lines in text using Record.Line, leaving non-JSON lines unchanged.
func Readable(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if record, ok := parseRecord(strings.TrimSuffix(line, "\r")); ok {
			lines[i] = record.Line()
		}
	}
	return strings.Join(lines, "\n")
}

// Filter restricts which log records match a read or follow query.
type Filter struct {
	// Level sets the minimum severity, or matches any when empty.
	Level string
	// Component matches a record component or source directory name.
	Component string
	// Session matches a session ID prefix.
	Session string
	// Since restricts to records at or after this timestamp, ignored if zero.
	Since time.Time
	// Search requires all whitespace-separated terms (case-insensitive) to appear in the record.
	Search string
}

// Pass reports whether r matches f. Records without timestamps or levels pass those respective filters.
func (f Filter) Pass(r Record) bool {
	if f.Level != "" && r.Level != "" && slices.Index(weights, r.Level) < slices.Index(weights, f.Level) {
		return false
	}
	if !f.Since.IsZero() && !r.Time.IsZero() && r.Time.Before(f.Since) {
		return false
	}
	if f.Session != "" && !strings.HasPrefix(r.Session, f.Session) && !strings.Contains(r.Text, f.Session) {
		return false
	}
	if f.Component != "" && !strings.EqualFold(r.Component, f.Component) && !In(r.Caller, strings.ToLower(f.Component)) {
		return false
	}
	text := strings.ToLower(r.Text)
	for _, word := range strings.Fields(strings.ToLower(f.Search)) {
		if !strings.Contains(text, word) {
			return false
		}
	}
	return true
}

// ago matches relative durations such as 90s, 30m, 2h, 1d, or 1w.
var ago = lazyRegexp(`^(\d+)\s*([smhdw])$`)

// Since parses a relative duration (such as 30m or 1d), date, date-time, or time-of-day relative to now.
func Since(words string, now time.Time) (time.Time, error) {
	words = strings.ToLower(strings.TrimSpace(words))
	if m := ago().FindStringSubmatch(words); m != nil {
		n, err := strconv.Atoi(m[1])
		units := map[string]time.Duration{"s": time.Second, "m": time.Minute, "h": time.Hour, "d": 24 * time.Hour, "w": 7 * 24 * time.Hour}
		if err != nil || n > int(100*365*24*time.Hour/units[m[2]]) {
			return time.Time{}, fmt.Errorf("%s is too far in the past. Use a duration like 30m, 2h, or 1d, or a time like 2026-12-01 09:30.",
				words)
		}
		return now.Add(-time.Duration(n) * units[m[2]]), nil
	}
	for _, layout := range []string{time.DateTime, "2006-01-02 15:04", "2006-01-02T15:04:05", "2006-01-02T15:04", time.DateOnly} {
		if at, err := time.ParseInLocation(layout, words, time.Local); err == nil {
			return at, nil
		}
	}
	for _, layout := range []string{time.TimeOnly, "15:04"} {
		if at, err := time.ParseInLocation(layout, words, time.Local); err == nil {
			y, m, d := now.Date()
			return time.Date(y, m, d, at.Hour(), at.Minute(), at.Second(), 0, time.Local), nil
		}
	}
	return time.Time{}, fmt.Errorf("%s is not a valid time. Use a duration like 30m, 2h, or 1d, or a time like 2026-12-01 09:30 or 09:30.",
		strconv.Quote(words))
}

// Reading is what Tail read from a log.
type Reading struct {
	// Records are the last records that passed the filter, oldest first, and Cut is set when earlier records passed it too.
	Records []Record
	Cut     bool
	// Components, Sessions and Levels are the distinct values among every record that passed the filter, the ones the count left out
	// included: components and sessions sorted, levels from the least to the most severe.
	Components, Sessions, Levels []string
	// Ends holds a point for each path, after the last line read from it, where a follow of the log goes on.
	Ends []Point
}

// Tail reads the logs at paths whole, each with up to keep of its rotated older files when older is set, and returns the last count
// records that pass filter. Records of several paths are merged by time. The last line of a file counts only once a line break ends it,
// or once the file has not grown for settled: a line still being written is left to a follow from the end point.
func Tail(ctx context.Context, paths []string, keep int, older bool, filter Filter, count int) (Reading, error) {
	count = max(count, 0)
	read := Reading{Ends: make([]Point, len(paths))}
	seen := choices{components: map[string]bool{}, sessions: map[string]bool{}, levels: map[string]bool{}}
	passed := 0
	var all []Record
	for i, path := range paths {
		kept, n, end, err := tailOne(ctx, path, keep, older, filter, count, seen)
		if err != nil {
			return Reading{}, err
		}
		all, passed, read.Ends[i] = append(all, kept...), passed+n, end
	}
	if len(paths) > 1 {
		slices.SortStableFunc(all, func(a, b Record) int { return a.Time.Compare(b.Time) })
	}
	read.Records = all[max(len(all)-count, 0):]
	read.Cut = passed > len(read.Records)
	read.Components, read.Sessions = slices.Sorted(maps.Keys(seen.components)), slices.Sorted(maps.Keys(seen.sessions))
	for _, level := range weights {
		if seen.levels[level] {
			read.Levels = append(read.Levels, level)
		}
	}
	return read, nil
}

// choices gathers the distinct components, sessions and levels of the records a read passed.
type choices struct {
	components, sessions, levels map[string]bool
}

// add counts the values of record among the choices.
func (c choices) add(record Record) {
	if record.Component != "" {
		c.components[record.Component] = true
	}
	if record.Session != "" {
		c.sessions[record.Session] = true
	}
	if record.Level != "" {
		c.levels[record.Level] = true
	}
}

// tailOne reads one path for Tail: its rotated older files, oldest first, when older is set, then the file at the path. It returns the
// last count records that passed, how many passed in all, and the point after the last line read.
func tailOne(ctx context.Context, path string, keep int, older bool, filter Filter, count int, seen choices) ([]Record, int, Point, error) {
	// The end point of an empty file at the path is the end of the newest rotated file, whose mark names the file rotated before it.
	keep = max(keep, 0)
	most := 2
	if older {
		most = max(keep, most)
	}
	links := openChain(path, most)
	defer closeLinks(links)
	backups := links
	var live *link
	if len(links) > 0 && links[0].live {
		live, backups = &links[0], links[1:]
	}
	var kept []Record
	passed := 0
	take := func(record Record) {
		// Unstamped lines are left out when a level or a time narrows the read.
		if record.Time.IsZero() && (filter.Level != "" || !filter.Since.IsZero()) || !filter.Pass(record) {
			return
		}
		passed++
		seen.add(record)
		if kept = append(kept, record); len(kept) > 2*count {
			kept = slices.Clone(kept[len(kept)-count:])
		}
	}
	if older {
		for _, l := range slices.Backward(backups[:min(keep, len(backups))]) {
			if err := scan(ctx, l.f, l.size, take); err != nil {
				return nil, 0, Point{}, err
			}
		}
	}
	at := int64(0)
	if live != nil {
		at = settledEnd(*live)
		if err := scan(ctx, live.f, at, take); err != nil {
			return nil, 0, Point{}, err
		}
	}
	if at == 0 {
		end, err := endOf(backups)
		return kept[max(len(kept)-count, 0):], passed, end, err
	}
	var prior []byte
	if len(backups) > 0 {
		var err error
		if prior, err = firstLine(backups[0].f, backups[0].size); err != nil {
			return nil, 0, Point{}, err
		}
	}
	mark, err := markAt(live.f, at, prior)
	return kept[max(len(kept)-count, 0):], passed, Point{Offset: at, Mark: mark}, err
}

// scanCheck is how many lines scan reads between two looks at whether its context ended.
const scanCheck = 4096

// scan reads the first size bytes of f line by line and calls each with every record they hold, the lines that start no record folded
// into the stamped record before them. A blank line that continues no record is left out. The last line counts though no line break ends
// it.
func scan(ctx context.Context, f io.ReaderAt, size int64, each func(Record)) error {
	read := bufio.NewReaderSize(io.NewSectionReader(f, 0, size), 64<<10)
	var last Record
	held := false
	for n := 0; ; n++ {
		if n%scanCheck == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		line, err := read.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r"); line != "" {
			line = strings.ToValidUTF8(line, "�")
			record, starts := Parse(line)
			switch {
			case !starts && held && !last.Time.IsZero():
				last.Text += "\n" + line
				last.Message += "\n" + line
			case strings.TrimSpace(line) == "":
			default:
				if held {
					each(last)
				}
				last, held = record, true
			}
		}
		if err != nil {
			break
		}
	}
	if held {
		each(last)
	}
	return nil
}
