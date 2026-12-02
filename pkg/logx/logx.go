// Package logx holds where the log of the process goes and how a log file is written. The code writes its records through the log package
// of zerolog, whose logger writes to Out, and what a library writes through slog or the standard log package goes there too. Every record
// says where it comes from in its caller field
package logx

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/x/term"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// Where every record of the process's log goes: kept, and shown nowhere, until the logs host takes them and Route sends the records
// where that host writes them, the files and, as far as the settings say the terminal shows the log, the terminal; drawn on the
// terminal that far once the host gave the sink back. A length of time in a record reads as time.Duration writes it
var Out = start()

// Most records kept before the logs host takes them, the oldest dropped past it
const heldMost = 2000

// Field a record carries as true when its words were said to the person on the terminal as it was written, such as a notice printed
// there: the files keep the record and the terminal never shows it, so the person reads the words once
const Told = "told"

// The field as a record that carries it holds it
var told = []byte(`"` + Told + `":true`)

// A place the records of a log go that can change while loggers write to it, so every logger made over it follows the change
type Sink struct {
	to atomic.Pointer[place]
	// Least level the files take and the least the terminal shows, the process writing records from the lower of the two
	files, shown atomic.Int32

	mu sync.Mutex
	// Records written before the logs host took them, and whether it did, after which none are kept
	held  [][]byte
	taken bool
}

// Writer the records go to
type place struct {
	writer zerolog.LevelWriter
}

// The sink before the logs host takes it: the records of every level kept for the files that host opens and for the terminal, which
// shows none of them until the host read in the settings what it shows, and the logger of the log package made to write to it
func start() *Sink {
	zerolog.DurationFieldFormat = zerolog.DurationFormatString
	// To the millisecond, so the records of several files read as one stay in the order they were written
	zerolog.TimeFieldFormat = "2006-01-02T15:04:05.000Z07:00"
	s := &Sink{}
	s.files.Store(int32(zerolog.TraceLevel))
	s.shown.Store(int32(zerolog.Disabled))
	s.global()
	s.to.Store(&place{writer: keeper{sink: s, terminal: Console()}})
	log.Logger = zerolog.New(s).Level(zerolog.TraceLevel).Hook(origin{}).With().Timestamp().Logger()
	slog.SetDefault(Slog())
	return s
}

// Has the process write the records from the lower of the levels the files and the terminal take up, through zerolog's global level, which
// every logger reads at once and none has to be made again for
func (s *Sink) global() {
	zerolog.SetGlobalLevel(min(zerolog.Level(s.files.Load()), zerolog.Level(s.shown.Load())))
}

// Logger for a library that writes its log through slog: its records go through the logger of the process as that is when each is
// written, at the level slog gave them. It is the default of slog, which the standard log package writes through too
func Slog() *slog.Logger {
	return slog.New(bridge{})
}

// Handler of slog whose records go to the logger of the process, with the fields and groups the library gave its logger
type bridge struct {
	shaped []func(slog.Handler) slog.Handler
}

// The handler over the logger of the process as it is now, so a level or a writer the process changed holds for the library too
func (b bridge) now() slog.Handler {
	var handler slog.Handler = zerolog.NewSlogHandler(log.Logger)
	for _, shape := range b.shaped {
		handler = shape(handler)
	}
	return handler
}

func (b bridge) Enabled(ctx context.Context, level slog.Level) bool {
	return b.now().Enabled(ctx, level)
}

func (b bridge) Handle(ctx context.Context, record slog.Record) error {
	return b.now().Handle(ctx, record)
}

func (b bridge) WithAttrs(attrs []slog.Attr) slog.Handler {
	return bridge{shaped: append(slices.Clip(b.shaped), func(h slog.Handler) slog.Handler { return h.WithAttrs(attrs) })}
}

func (b bridge) WithGroup(name string) slog.Handler {
	return bridge{shaped: append(slices.Clip(b.shaped), func(h slog.Handler) slog.Handler { return h.WithGroup(name) })}
}

func (s *Sink) Write(record []byte) (int, error) {
	return s.to.Load().writer.Write(record)
}

func (s *Sink) WriteLevel(level zerolog.Level, record []byte) (int, error) {
	return s.to.Load().writer.WriteLevel(level, record)
}

// Sends the records to the writer from now on, and gives what sends them back where they went
func (s *Sink) Route(w io.Writer) (back func()) {
	was := s.to.Swap(&place{writer: leveled(w)})
	return func() { s.to.Store(was) }
}

// Has every record written from now on have its texts rewritten before it goes where it goes, as Rewritten rewrites them
func (s *Sink) Mask(rewrite func(text string) string) {
	s.to.Store(&place{writer: Rewritten(s.to.Load().writer, rewrite)})
}

// The records written since the process started, each a line of JSON, given once to the logs host, which writes them to the files and
// shows the terminal what it shows of them; none are kept after
func (s *Sink) Held() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	held := s.held
	s.held, s.taken = nil, true
	return held
}

// Writer of the records nothing else takes: before the logs host took the sink it keeps a copy of each for that host, and shows none,
// as nothing said yet what the terminal shows; once the host took those kept, as when it gave the sink back as it closed, it draws each
// on the terminal as far as the terminal shows the log
type keeper struct {
	sink     *Sink
	terminal zerolog.LevelWriter
}

// A record handed over with no level is one of no level
func (k keeper) Write(record []byte) (int, error) {
	return k.WriteLevel(zerolog.NoLevel, record)
}

func (k keeper) WriteLevel(level zerolog.Level, record []byte) (int, error) {
	k.sink.mu.Lock()
	if k.sink.taken {
		k.sink.mu.Unlock()
		return k.terminal.WriteLevel(level, record)
	}
	defer k.sink.mu.Unlock()
	if len(k.sink.held) == heldMost {
		k.sink.held = slices.Delete(k.sink.held, 0, 1)
	}
	k.sink.held = append(k.sink.held, bytes.Clone(record))
	return len(record), nil
}

// Has the process write its records from the level up from now on for its files. The terminal shows what Show says whatever this is
func SetLevel(level zerolog.Level) {
	Out.files.Store(int32(level))
	Out.global()
}

// Has the terminal show the records from the level up from now on, zerolog.Disabled for none, the process writing them from there when it
// wrote fewer
func Show(level zerolog.Level) {
	Out.shown.Store(int32(level))
	Out.global()
}

// Writer drawing each record on the terminal's error stream as a person reads it, from the level Show last said up and none before Show
// said one, without the place in the code it was written from, and never a record whose words the person was told there already
func Console() zerolog.LevelWriter {
	return shown{console: zerolog.ConsoleWriter{Out: os.Stderr, NoColor: !term.IsTerminal(os.Stderr.Fd()), TimeFormat: time.DateTime,
		PartsExclude: []string{zerolog.CallerFieldName}}}
}

// The terminal's writer, which draws the records from the level Show said up
type shown struct {
	console zerolog.ConsoleWriter
}

// A record handed over with no level is one of no level
func (w shown) Write(record []byte) (int, error) {
	return w.WriteLevel(zerolog.NoLevel, record)
}

func (w shown) WriteLevel(level zerolog.Level, record []byte) (int, error) {
	if least := zerolog.Level(Out.shown.Load()); least == zerolog.Disabled || level < least || bytes.Contains(record, told) {
		return len(record), nil
	}
	return w.console.Write(record)
}

// The writer as one told the level of each record, which it is handed as it is when it takes levels itself
func leveled(w io.Writer) zerolog.LevelWriter {
	if taking, ok := w.(zerolog.LevelWriter); ok {
		return taking
	}
	return zerolog.LevelWriterAdapter{Writer: w}
}

// Hook that puts where a record comes from into it: the file and line of the call that wrote it, the file named by its package path below
// the module of the program, past the frames of zerolog, slog, the standard log package and this package
type origin struct{}

func (origin) Run(e *zerolog.Event, _ zerolog.Level, _ string) {
	if at := caller(); at != "" {
		e.Str(zerolog.CallerFieldName, at)
	}
}

// Module the program is built from, below which a caller names the packages of the program
var module = strings.TrimSuffix(reflect.TypeFor[Sink]().PkgPath(), "/pkg/logx")

// Where the record being written comes from: the file and line of the first frame of the stack outside the logging itself, its file
// named by its package path, below the module for a package of the program, such as internal/gateway/link.go:139; empty when none is
func caller() string {
	var pcs [32]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		frame, more := frames.Next()
		if pkg := packageOf(frame.Function); pkg != "" && !logging(pkg) {
			return strings.TrimPrefix(pkg, module+"/") + "/" + path.Base(frame.File) + ":" + strconv.Itoa(frame.Line)
		}
		if !more {
			return ""
		}
	}
}

// Package path of a function as the runtime names it, such as github.com/nickheyer/icebath/v2/internal/gateway of
// github.com/nickheyer/icebath/v2/internal/gateway.(*Link).Receive; empty for a name that holds none
func packageOf(function string) string {
	slash := strings.LastIndexByte(function, '/')
	dot := strings.IndexByte(function[slash+1:], '.')
	if dot < 0 {
		return ""
	}
	return function[:slash+1+dot]
}

// Whether frames of the package are the logging itself rather than where a record comes from
func logging(pkg string) bool {
	switch {
	case pkg == "log", pkg == "log/slog", strings.HasPrefix(pkg, "log/slog/"), pkg == "runtime":
		return true
	case pkg == "github.com/rs/zerolog", strings.HasPrefix(pkg, "github.com/rs/zerolog/"):
		return true
	}
	return pkg == module+"/pkg/logx"
}

// Writer handing each record on to next with every text in it put through rewrite: its message and each value of its fields that is
// text, those inside lists and groups too. The names of the fields, the level and the time stay as they are, and a record that is no JSON
// goes through rewrite whole
func Rewritten(next io.Writer, rewrite func(text string) string) zerolog.LevelWriter {
	return rewriter{next: leveled(next), rewrite: rewrite}
}

type rewriter struct {
	next    zerolog.LevelWriter
	rewrite func(text string) string
}

func (r rewriter) Write(record []byte) (int, error) {
	rewritten, _ := Rewrite(record, r.rewrite)
	if _, err := r.next.Write(rewritten); err != nil {
		return 0, err
	}
	return len(record), nil
}

func (r rewriter) WriteLevel(level zerolog.Level, record []byte) (int, error) {
	rewritten, _ := Rewrite(record, r.rewrite)
	if _, err := r.next.WriteLevel(level, rewritten); err != nil {
		return 0, err
	}
	return len(record), nil
}

// The record with its texts rewritten as Rewritten rewrites them, a line as the one it was handed, and the fields at its top that are
// text, rewritten too, by name; a record that is no JSON object comes back whole through rewrite, with no fields
func Rewrite(record []byte, rewrite func(text string) string) ([]byte, map[string]string) {
	read := json.NewDecoder(bytes.NewReader(record))
	read.UseNumber()
	var out bytes.Buffer
	out.Grow(len(record))
	write := json.NewEncoder(&out)
	write.SetEscapeHTML(false)
	top := map[string]string{}
	if err := value(read, &out, write, rewrite, top); err != nil || read.More() || !bytes.HasPrefix(out.Bytes(), []byte("{")) {
		return []byte(rewrite(string(record))), nil
	}
	out.WriteByte('\n')
	return out.Bytes(), top
}

// Copies the next value of the record to out, its texts rewritten; top, given for the record itself, takes the fields of it that are text
// by name, and its level and time are kept as they are
func value(read *json.Decoder, out *bytes.Buffer, write *json.Encoder, rewrite func(string) string, top map[string]string) error {
	token, err := read.Token()
	if err != nil {
		return err
	}
	switch token := token.(type) {
	case json.Delim:
		out.WriteRune(rune(token))
		for i := 0; read.More(); i++ {
			if i > 0 {
				out.WriteByte(',')
			}
			key, kept := "", false
			if token == '{' {
				name, err := read.Token()
				if err != nil {
					return err
				}
				key, _ = name.(string)
				if err := text(out, write, key); err != nil {
					return err
				}
				out.WriteByte(':')
				kept = top != nil && (key == zerolog.LevelFieldName || key == zerolog.TimestampFieldName)
			}
			if kept {
				var as json.RawMessage
				if err := read.Decode(&as); err != nil {
					return err
				}
				out.Write(as)
				said(top, key, as)
				continue
			}
			if top != nil && token == '{' {
				start := out.Len()
				if err := value(read, out, write, rewrite, nil); err != nil {
					return err
				}
				said(top, key, out.Bytes()[start:])
				continue
			}
			if err := value(read, out, write, rewrite, nil); err != nil {
				return err
			}
		}
		end, err := read.Token()
		if err != nil {
			return err
		}
		out.WriteRune(rune(end.(json.Delim)))
	case string:
		return text(out, write, rewrite(token))
	case json.Number:
		out.WriteString(token.String())
	case bool:
		out.WriteString(strconv.FormatBool(token))
	default:
		out.WriteString("null")
	}
	return nil
}

// Keeps the value of a field at the top of a record in the fields by its name when it is text
func said(top map[string]string, key string, encoded []byte) {
	if len(encoded) == 0 || encoded[0] != '"' {
		return
	}
	var value string
	if json.Unmarshal(encoded, &value) == nil {
		top[key] = value
	}
}

// Writes the text to out as JSON, with no line end after it
func text(out *bytes.Buffer, write *json.Encoder, value string) error {
	if err := write.Encode(value); err != nil {
		return err
	}
	out.Truncate(out.Len() - 1)
	return nil
}
