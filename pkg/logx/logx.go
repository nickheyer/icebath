// Package logx routes process logs (zerolog, slog, and standard log) to log files and stderr with caller locations.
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

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// installed is the global log Sink. It is made at import, since it is installed as the zerolog and slog default, and that has to be
// done before anything in the process logs, in a package's tests as in the program, and before a test puts its own logger in place.
var installed = start()

// Out returns the global log Sink, buffering records until routed to log files and console.
func Out() *Sink {
	return installed
}

// heldMost is the maximum number of early log records buffered before routing.
const heldMost = 2000

// Told marks log records with a message already printed to stderr so Console skips them.
const Told = "told"

// told is the JSON fragment checked to suppress duplicate stderr output.
var told = []byte(`"` + Told + `":true`)

// Sink forwards log records to a swappable writer and buffers early records until routed.
type Sink struct {
	to atomic.Pointer[place]
	// Minimum log levels enabled for log files and console output.
	files, shown atomic.Int32

	mu sync.Mutex
	// Buffered early records and whether they have been drained.
	held  [][]byte
	taken bool
}

// place wraps the active LevelWriter for atomic swaps.
type place struct {
	writer zerolog.LevelWriter
}

// start makes the Sink Out returns, configures zerolog formats, and installs the default slog bridge.
func start() *Sink {
	zerolog.DurationFieldFormat = zerolog.DurationFormatString
	// Millisecond precision preserves ordering across merged log files.
	zerolog.TimeFieldFormat = "2006-01-02T15:04:05.000Z07:00"
	s := &Sink{}
	s.files.Store(int32(zerolog.TraceLevel))
	s.shown.Store(int32(zerolog.Disabled))
	s.global()
	s.to.Store(&place{writer: keeper{sink: s, console: Console()}})
	log.Logger = zerolog.New(s).Level(zerolog.TraceLevel).Hook(origin{}).With().Timestamp().Logger()
	slog.SetDefault(Slog())
	return s
}

// global sets the zerolog global level to the minimum of file and console levels.
func (s *Sink) global() {
	zerolog.SetGlobalLevel(min(zerolog.Level(s.files.Load()), zerolog.Level(s.shown.Load())))
}

// Slog returns a *slog.Logger that forwards records to the global zerolog logger.
func Slog() *slog.Logger {
	return slog.New(bridge{})
}

// bridge is a slog.Handler forwarding to the current global zerolog logger.
type bridge struct {
	shaped []func(slog.Handler) slog.Handler
}

// now returns a zerolog slog handler wrapped with all accumulated attributes and groups.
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

// Route swaps the destination writer for Out and returns a function that restores the previous writer.
func (s *Sink) Route(w io.Writer) (back func()) {
	was := s.to.Swap(&place{writer: leveled(w)})
	return func() { s.to.Store(was) }
}

// Mask wraps the current Sink writer with Rewritten using rewrite.
func (s *Sink) Mask(rewrite func(text string) string) {
	s.to.Store(&place{writer: Rewritten(s.to.Load().writer, rewrite)})
}

// Held drains and returns buffered early JSON log records, disabling further buffering.
func (s *Sink) Held() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	held := s.held
	s.held, s.taken = nil, true
	return held
}

// keeper buffers early log records until Held is called, then writes subsequent records to console.
type keeper struct {
	sink    *Sink
	console zerolog.LevelWriter
}

// Write forwards unleveled records as zerolog.NoLevel.
func (k keeper) Write(record []byte) (int, error) {
	return k.WriteLevel(zerolog.NoLevel, record)
}

func (k keeper) WriteLevel(level zerolog.Level, record []byte) (int, error) {
	k.sink.mu.Lock()
	if k.sink.taken {
		k.sink.mu.Unlock()
		return k.console.WriteLevel(level, record)
	}
	defer k.sink.mu.Unlock()
	if len(k.sink.held) == heldMost {
		k.sink.held = slices.Delete(k.sink.held, 0, 1)
	}
	k.sink.held = append(k.sink.held, bytes.Clone(record))
	return len(record), nil
}

// SetLevel sets the minimum log level for file output.
func SetLevel(level zerolog.Level) {
	out := Out()
	out.files.Store(int32(level))
	out.global()
}

// Show sets the minimum log level for stderr console output (zerolog.Disabled disables it).
func Show(level zerolog.Level) {
	out := Out()
	out.shown.Store(int32(level))
	out.global()
}

// Console returns a LevelWriter that writes log records as plain lines according to Show, to standard error or to the writer given to
// Aside.
func Console() zerolog.LevelWriter {
	return shown{console: zerolog.ConsoleWriter{Out: consoleOut{}, NoColor: true, TimeFormat: time.DateTime,
		PartsExclude: []string{zerolog.CallerFieldName}}}
}

// aside is the writer console records go to instead of standard error, nil while they go to standard error.
var aside atomic.Pointer[io.Writer]

// Aside sends every console record to w instead of standard error until back runs. A program that runs an icebath server in its own
// process passes its own writer, or io.Discard, so nothing icebath logs reaches the program's standard error. w is written from several
// goroutines.
func Aside(w io.Writer) (back func()) {
	was := aside.Swap(&w)
	return func() { aside.Store(was) }
}

// consoleOut writes to the writer given to Aside. Without one it writes to os.Stderr, read at each write.
type consoleOut struct{}

func (consoleOut) Write(p []byte) (int, error) {
	if to := aside.Load(); to != nil {
		return (*to).Write(p)
	}
	return os.Stderr.Write(p)
}

// shown filters console log records by level and the Told field.
type shown struct {
	console zerolog.ConsoleWriter
}

// Write forwards unleveled records as zerolog.NoLevel.
func (w shown) Write(record []byte) (int, error) {
	return w.WriteLevel(zerolog.NoLevel, record)
}

func (w shown) WriteLevel(level zerolog.Level, record []byte) (int, error) {
	if least := zerolog.Level(Out().shown.Load()); least == zerolog.Disabled || level < least || bytes.Contains(record, told) {
		return len(record), nil
	}
	return w.console.Write(record)
}

// leveled adapts w to zerolog.LevelWriter if it does not already implement it.
func leveled(w io.Writer) zerolog.LevelWriter {
	if taking, ok := w.(zerolog.LevelWriter); ok {
		return taking
	}
	return zerolog.LevelWriterAdapter{Writer: w}
}

// origin is a zerolog.Hook that populates the caller field outside logging packages.
type origin struct{}

func (origin) Run(e *zerolog.Event, _ zerolog.Level, _ string) {
	if at := caller(); at != "" {
		e.Str(zerolog.CallerFieldName, at)
	}
}

// module is the Go module import path prefix stripped from caller paths, read on first use.
var module = sync.OnceValue(func() string { return strings.TrimSuffix(reflect.TypeFor[Sink]().PkgPath(), "/pkg/logx") })

// caller returns the relative file and line for the first stack frame outside logging packages.
func caller() string {
	var pcs [32]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	root := module()
	for {
		frame, more := frames.Next()
		if pkg := packageOf(frame.Function); pkg != "" && !logging(pkg) {
			return strings.TrimPrefix(pkg, root+"/") + "/" + path.Base(frame.File) + ":" + strconv.Itoa(frame.Line)
		}
		if !more {
			return ""
		}
	}
}

// packageOf extracts the package import path from a runtime function name, ignoring slashes inside generic type parameters.
func packageOf(function string) string {
	depth, slash := 0, -1
	for i := 0; i < len(function); i++ {
		switch function[i] {
		case '[':
			depth++
		case ']':
			depth = max(depth-1, 0)
		case '/':
			if depth == 0 {
				slash = i
			}
		}
	}
	dot := strings.IndexByte(function[slash+1:], '.')
	if dot < 0 {
		return ""
	}
	return function[:slash+1+dot]
}

// logging reports whether pkg is an internal logging package.
func logging(pkg string) bool {
	switch {
	case pkg == "log", pkg == "log/slog", strings.HasPrefix(pkg, "log/slog/"), pkg == "runtime":
		return true
	case pkg == "github.com/rs/zerolog", strings.HasPrefix(pkg, "github.com/rs/zerolog/"):
		return true
	}
	return pkg == module()+"/pkg/logx"
}

// Rewritten wraps next to pass all string values in JSON log records through rewrite, passing non-JSON records through rewrite verbatim.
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

// Rewrite transforms string values in a JSON log record via rewrite and returns top-level string fields.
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

// value recursively rewrites JSON tokens into out while recording top-level string fields in top.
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

// said records a decoded JSON string value in top under key.
func said(top map[string]string, key string, encoded []byte) {
	if len(encoded) == 0 || encoded[0] != '"' {
		return
	}
	var value string
	if json.Unmarshal(encoded, &value) == nil {
		top[key] = value
	}
}

// text JSON-encodes value into out without a trailing newline.
func text(out *bytes.Buffer, write *json.Encoder, value string) error {
	if err := write.Encode(value); err != nil {
		return err
	}
	out.Truncate(out.Len() - 1)
	return nil
}
