package logs

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/rs/zerolog"

	"github.com/nickheyer/icebath/v2/pkg/logx"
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
	stamped = regexp.MustCompile(`^\[?(\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?)\]?\s*`)
	// weighed matches a log level token following the timestamp.
	weighed = regexp.MustCompile(`^\[?(TRACE|TRC|DEBUG|DBG|INFO|INF|WARNING|WARN|WRN|ERROR|ERR|CRITICAL|FATAL|FTL|PANIC|PNC)\]?(?::?\s+|:?$)`)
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
	if m := stamped.FindStringSubmatchIndex(rest); m != nil {
		record.Time = when(rest[m[2]:m[3]])
		rest = rest[m[1]:]
	}
	if m := weighed.FindStringSubmatchIndex(rest); m != nil {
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

// back matches relative durations such as 90s, 30m, 2h, 1d, or 1w.
var back = regexp.MustCompile(`^(\d+)\s*([smhdw])$`)

// Since parses a relative duration (such as 30m or 1d), date, date-time, or time-of-day relative to now.
func Since(words string, now time.Time) (time.Time, error) {
	words = strings.ToLower(strings.TrimSpace(words))
	if m := back.FindStringSubmatch(words); m != nil {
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

// tailMost caps the bytes read from the end of one file when scanning for matching records.
const tailMost = 64 << 20

// tailFirst is the initial tail read size, quadrupled until count matching records are found.
const tailFirst = 256 << 10

// Tail returns up to count matching records from the ends of paths (up to ends) sorted by timestamp, and whether earlier matches were
// truncated.
func Tail(paths []string, ends []int64, filter Filter, count int) ([]Record, bool) {
	var all []Record
	cut := false
	for i, at := range paths {
		end := int64(-1)
		if i < len(ends) {
			end = ends[i]
		}
		records, more := tail(at, end, filter, count)
		all, cut = append(all, records...), cut || more
	}
	if len(paths) > 1 {
		slices.SortStableFunc(all, func(a, b Record) int { return a.Time.Compare(b.Time) })
	}
	if len(all) > count {
		all, cut = all[len(all)-count:], true
	}
	return all, cut
}

// tail returns up to count matching records from path up to end (or file size if negative), and whether earlier records were omitted.
func tail(path string, end int64, filter Filter, count int) ([]Record, bool) {
	f, err := logx.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, false
	}
	if end < 0 || end > info.Size() {
		end = info.Size()
	}
	for window := int64(tailFirst); ; window *= 4 {
		start := max(end-window, 0)
		data := make([]byte, end-start)
		n, err := f.ReadAt(data, start)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, false
		}
		data = data[:n]
		if start > 0 {
			// Discard the partial first line when seeking mid-file.
			if at := bytes.IndexByte(data, '\n'); at >= 0 {
				data = data[at+1:]
			} else {
				data = nil
			}
		}
		var passed []Record
		for _, record := range records(string(bytes.ToValidUTF8(data, []byte("�")))) {
			// Skip unstamped continuation or plain lines when filtering by level or timestamp.
			if record.Time.IsZero() && (filter.Level != "" || !filter.Since.IsZero()) {
				continue
			}
			if filter.Pass(record) {
				passed = append(passed, record)
			}
		}
		if len(passed) >= count || start == 0 || window >= tailMost {
			return passed[max(len(passed)-count, 0):], len(passed) > count || start > 0
		}
	}
}

// records parses lines into records, folding unstamped continuation lines into the preceding timestamped record.
func records(text string) []Record {
	var out []Record
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSuffix(line, "\r"); line == "" {
			continue
		}
		record, starts := Parse(line)
		if !starts && len(out) > 0 && !out[len(out)-1].Time.IsZero() {
			last := &out[len(out)-1]
			last.Text += "\n" + line
			last.Message += "\n" + line
			continue
		}
		out = append(out, record)
	}
	return out
}

// Ends returns the current byte size of each file in paths for resuming with Follow.
func Ends(paths []string) []int64 {
	out := make([]int64, len(paths))
	for i, at := range paths {
		if info, err := os.Stat(at); err == nil {
			out[i] = info.Size()
		}
	}
	return out
}

// followEvery is the polling interval when following log files.
const followEvery = 300 * time.Millisecond

// Follow tails paths starting at offsets, calling send with matching new records until ctx cancels or send returns an error.
// Rotated or truncated files are reopened and read from offset 0.
func Follow(ctx context.Context, paths []string, offsets []int64, filter Filter, send func(records []Record, offsets []int64) error) error {
	followers := make([]*follower, len(paths))
	for i, at := range paths {
		followers[i] = &follower{path: at, offset: -1, filter: filter}
		if i < len(offsets) {
			followers[i].offset = offsets[i]
		}
	}
	defer func() {
		for _, f := range followers {
			f.close()
		}
	}()
	tick := time.NewTicker(followEvery)
	defer tick.Stop()
	for {
		var found []Record
		for _, f := range followers {
			found = append(found, f.poll()...)
		}
		if len(found) > 0 {
			if len(followers) > 1 {
				slices.SortStableFunc(found, func(a, b Record) int { return a.Time.Compare(b.Time) })
			}
			at := make([]int64, len(followers))
			for i, f := range followers {
				at[i] = f.offset - int64(len(f.pending))
			}
			if err := send(found, at); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// lastKept is the number of trailing bytes remembered before f.offset to detect file truncation and rewrite.
const lastKept = 64

// follower tracks tailing state for one log file across polls, including partial lines and continuation filter inheritance.
type follower struct {
	path    string
	f       *os.File
	at      os.FileInfo
	offset  int64
	last    []byte
	pending []byte
	filter  Filter
	started bool
	carry   bool
}

// holds verifies the bytes immediately preceding f.offset match f.last to detect truncation followed by new writes.
func (f *follower) holds() bool {
	if len(f.last) == 0 {
		return true
	}
	start := f.offset - int64(len(f.last))
	if start < 0 {
		return false
	}
	now := make([]byte, len(f.last))
	n, err := f.f.ReadAt(now, start)
	return n == len(now) && (err == nil || errors.Is(err, io.EOF)) && bytes.Equal(now, f.last)
}

// poll reads newly appended matching records from f, resetting on truncation or reopening after file rotation.
func (f *follower) poll() []Record {
	if f.f == nil {
		opened, err := logx.Open(f.path)
		if err != nil {
			return nil
		}
		info, err := opened.Stat()
		if err != nil {
			opened.Close()
			return nil
		}
		f.f, f.at = opened, info
		switch {
		case f.offset < 0:
			f.offset = info.Size()
		case f.offset > info.Size():
			f.reset()
		}
	}
	// Reset to offset 0 if the file shrank or its content prior to offset changed.
	if info, err := f.f.Stat(); err == nil && info.Size() < f.offset || !f.holds() {
		f.reset()
	}
	out := f.read()
	if now, err := os.Stat(f.path); err == nil && !os.SameFile(now, f.at) {
		f.close()
		f.reset()
		if opened, err := logx.Open(f.path); err == nil {
			if info, err := opened.Stat(); err == nil {
				f.f, f.at = opened, info
				out = append(out, f.read()...)
			} else {
				opened.Close()
			}
		}
	}
	return out
}

// read reads complete new lines beyond f.offset and returns those matching f.filter.
func (f *follower) read() []Record {
	data, err := io.ReadAll(io.NewSectionReader(f.f, f.offset, 1<<62))
	if err != nil || len(data) == 0 {
		return nil
	}
	f.offset += int64(len(data))
	// Keep the last lastKept bytes up to the new offset for truncation detection.
	last := append(slices.Clone(f.last), data...)
	f.last = slices.Clone(last[max(len(last)-lastKept, 0):])
	data = append(f.pending, data...)
	at := bytes.LastIndexByte(data, '\n')
	if at < 0 {
		f.pending = data
		return nil
	}
	f.pending = slices.Clone(data[at+1:])
	var out []Record
	for _, line := range strings.Split(string(bytes.ToValidUTF8(data[:at], []byte("�"))), "\n") {
		if line = strings.TrimSuffix(line, "\r"); line == "" {
			continue
		}
		record, starts := Parse(line)
		keep := false
		switch {
		case starts:
			f.started, f.carry = true, f.filter.Pass(record)
			keep = f.carry
		case f.started:
			keep = f.carry
		default:
			// Unstamped lines without a prior stamped record pass only when no level or time filter is set.
			keep = f.filter.Level == "" && f.filter.Since.IsZero() && f.filter.Pass(record)
		}
		if keep {
			out = append(out, record)
		}
	}
	return out
}

func (f *follower) reset() {
	f.offset, f.last, f.pending = 0, nil, nil
	f.started, f.carry = false, false
}

func (f *follower) close() {
	if f.f != nil {
		f.f.Close()
		f.f, f.at = nil, nil
	}
}
