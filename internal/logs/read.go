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

// One record of a log as a person reads it: a record of icebath, or a line of another log with the lines after it that say no time
type Record struct {
	// When it was written, zero for a line that says none
	Time time.Time
	// How much it weighs, one of the levels; empty for a line that says none
	Level   string
	Message string
	// Place in the code it was written from, and the part of icebath that is
	Caller, Component string
	Session, Profile  string
	// Every other field it holds, in order
	Fields []Field
	// The lines as the file holds them
	Text string
}

// A field of a record, its value as text
type Field struct {
	Name, Value string
}

// Levels of a record, the lightest first
var weights = []string{"trace", "debug", "info", "warn", "error", "fatal", "panic"}

// The level a word names in any case, such as WARNING or WRN for warn; false for a word that names none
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
	// A time a line of a log starts with, in brackets or not
	stamped = regexp.MustCompile(`^\[?(\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?)\]?\s*`)
	// A level a line of a log says after its time
	weighed = regexp.MustCompile(`^\[?(TRACE|TRC|DEBUG|DBG|INFO|INF|WARNING|WARN|WRN|ERROR|ERR|CRITICAL|FATAL|FTL|PANIC|PNC)\]?(?::?\s+|:?$)`)
)

// Layouts the time at the start of a line is read in, those without a zone in the local time
var layouts = []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999"}

// Time written at the start of a line or in a record, zero when it reads as none
func when(text string) time.Time {
	text = strings.Replace(text, ",", ".", 1)
	for _, layout := range layouts {
		if at, err := time.ParseInLocation(layout, text, time.Local); err == nil {
			return at
		}
	}
	return time.Time{}
}

// Reads a line of a log: a record of icebath, or a line of another log with the time and level it says. Whether it starts a record: a record
// of icebath, or a line that says its time; another line follows the record above it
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

// A record of icebath as a line of JSON holds it; false for a line that is none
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

// The record as a line a person reads: its time, level, session and part, then its message and fields; a line of another log as it is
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

// A value as a line shows it, quoted when it holds a space, a quote or is empty
func quoted(value string) string {
	if value == "" || strings.ContainsFunc(value, func(r rune) bool { return unicode.IsSpace(r) || r == '"' || r == '=' }) {
		return strconv.Quote(value)
	}
	return value
}

// A text of log lines with each record of icebath in it as a line a person reads, every other line as it is
func Readable(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if record, ok := parseRecord(strings.TrimSuffix(line, "\r")); ok {
			lines[i] = record.Line()
		}
	}
	return strings.Join(lines, "\n")
}

// Which records of a log are read
type Filter struct {
	// Least level a record has, any when empty
	Level string
	// Part of icebath the records are of, or a folder of the code they were written from
	Component string
	// Session the records are of, or the start of its id
	Session string
	// Records written from this time on, any for zero
	Since time.Time
	// Words every record holds, in any case
	Search string
}

// Whether the record passes the filter; one that says no time or level passes those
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

// A length of time back, such as 90s, 30m, 2h, 1d or 1w
var back = regexp.MustCompile(`^(\d+)\s*([smhdw])$`)

// The time the words say records are read from: a length of time back from now, such as 30m, 2h or 1d, a day, a day and time, or a time
// of today; an error a person reads for words that say none
func Since(words string, now time.Time) (time.Time, error) {
	words = strings.ToLower(strings.TrimSpace(words))
	if m := back.FindStringSubmatch(words); m != nil {
		n, err := strconv.Atoi(m[1])
		units := map[string]time.Duration{"s": time.Second, "m": time.Minute, "h": time.Hour, "d": 24 * time.Hour, "w": 7 * 24 * time.Hour}
		if err != nil || n > int(100*365*24*time.Hour/units[m[2]]) {
			return time.Time{}, fmt.Errorf("%s reaches back too far. Give a length such as 30m, 2h or 1d, or a time such as 2026-12-01 09:30.",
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
	return time.Time{}, fmt.Errorf("%s says no time. Give a length such as 30m, 2h or 1d, or a time such as 2026-12-01 09:30 or 09:30.",
		strconv.Quote(words))
}

// Most bytes of the end of one file read to fill a count of records through a filter
const tailMost = 64 << 20

// First bytes of the end of a file read, four times more each time until enough records pass
const tailFirst = 256 << 10

// The last records of the files up to the ends given, which pass the filter, as many as asked for: the files read as one by the time of
// each record. Whether more records pass before them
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

// The last records of one file up to the end given, the size of the file for a negative one, which pass the filter; whether more may pass
// before them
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
			// The first line is cut where the read began, so it is left out
			if at := bytes.IndexByte(data, '\n'); at >= 0 {
				data = data[at+1:]
			} else {
				data = nil
			}
		}
		var passed []Record
		for _, record := range records(string(bytes.ToValidUTF8(data, []byte("�")))) {
			// A line of a log that never says its time is left out by a level or a time, as neither is known of it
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

// The records of a text of log lines, each line that follows a record and says no time of its own kept with it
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

// Size of each file now, which a follow goes on from after a read up to it
func Ends(paths []string) []int64 {
	out := make([]int64, len(paths))
	for i, at := range paths {
		if info, err := os.Stat(at); err == nil {
			out[i] = info.Size()
		}
	}
	return out
}

// How often a followed log is looked at for what was written
const followEvery = 300 * time.Millisecond

// Sends the records written to the files from the offsets on that pass the filter, as they are written, with where the follow is in each
// file after them, until ctx ends or send fails: a file turned over is read to its end and then the new one from its start, and one emptied
// or turned over since its offset was given is read again from its start. The ends of the files are the offsets of those none is given for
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

// Most bytes of a followed file kept from just before where it was read to, which each look reads again to tell a file written over from
// one written on
const lastKept = 64

// One file followed: the file open, what it was as it was opened, where it was read to, the bytes just before that point as they were read,
// the end of a line not written whole yet, and the verdict of the filter on the last record, which the lines after it that say no time take
// once a record started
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

// Whether the file still holds, just before where it was read to, the bytes it held there when they were read: false for one cut and
// written past that point again between two looks, which its size alone does not tell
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

// The records written to the file since the last look that pass the filter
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
			f.offset = 0
		}
	}
	// A file cut, or cut and written past where it was read to, is read again from its start
	if info, err := f.f.Stat(); err == nil && info.Size() < f.offset || !f.holds() {
		f.offset, f.last, f.pending = 0, nil, nil
	}
	out := f.read()
	if now, err := os.Stat(f.path); err == nil && !os.SameFile(now, f.at) {
		f.close()
		f.offset, f.last, f.pending = 0, nil, nil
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

// Reads what the file holds past where it was read to, the records of its whole lines that pass the filter
func (f *follower) read() []Record {
	data, err := io.ReadAll(io.NewSectionReader(f.f, f.offset, 1<<62))
	if err != nil || len(data) == 0 {
		return nil
	}
	f.offset += int64(len(data))
	// The bytes just before the new end, which the bytes kept from before end where the new ones start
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
			// A line of a log that never says its time passes on its own words, as no time or level of it is known
			keep = f.filter.Level == "" && f.filter.Since.IsZero() && f.filter.Pass(record)
		}
		if keep {
			out = append(out, record)
		}
	}
	return out
}

func (f *follower) close() {
	if f.f != nil {
		f.f.Close()
		f.f, f.at = nil, nil
	}
}
