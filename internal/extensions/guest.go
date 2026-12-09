package extensions

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/nickheyer/icebath/v2/internal/config"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Starts an extension may make inside the window before it is left stopped, and the window
const (
	maxStarts   = 3
	startWindow = 5 * time.Minute
	// Time an extension gets to run its unload before it is ended
	unloadGrace = 3 * time.Second
	// Most of a line an extension writes that is held before it is written as a line of its own
	logLine = 64 << 10
)

// Why an extension stopped on purpose does not run
var errStopped = errors.New("the extension was stopped")

// Code of one extension of one profile: started the first time it is needed, started again after it ended on its own unless it keeps
// ending, and what it registered
type Guest struct {
	host      *Extensions
	profile   string
	extension *Extension
	mu        sync.Mutex
	process   Process
	conn      *wire.Conn
	regs      []*protocolv1.Registration
	// Sets of registrations the extension sent since it started, so a set sent while it loads is not replaced by the one load answered
	changes int
	// Closed once the start under way ended, and what ends that start before it is done
	starting chan struct{}
	abort    context.CancelFunc
	// Calls of icebath to the extension under way that are part of a load, its own load among them: a request it asks naming no cause while
	// any of them runs is taken as part of a load, so it never waits on an extension still starting that may be waiting on that load
	loadCalls atomic.Int32
	// Why its last start failed or it ended, and when it started lately
	failed error
	starts []time.Time
	// Stopped on purpose, so it is not started again
	stopped bool
	// Fetches of its secret stores under way, while which what it asks of the profile's settings and variables is read without the stores
	fetching atomic.Int32
	// Log of what it writes, closed as it stops
	log *logWriter
}

// Extension the guest runs
func (g *Guest) Extension() *Extension { return g.extension }

// Profile the guest runs for
func (g *Guest) Profile() string { return g.profile }

// What the extension registered, nothing before it started
func (g *Guest) Registrations() []*protocolv1.Registration {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.regs
}

// Why the extension is not running, nil while it runs or has not started
func (g *Guest) Failed() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.failed
}

// Why the extension is not started again when it is needed, nil when it is: it was stopped, or it ended too often of late, until a person
// starts it again
func (g *Guest) Held() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopped {
		return errStopped
	}
	if g.conn != nil || g.starting != nil || g.failed == nil {
		return nil
	}
	recent := 0
	for _, at := range g.starts {
		if time.Since(at) <= startWindow {
			recent++
		}
	}
	if recent < maxStarts {
		return nil
	}
	return g.failed
}

// Whether its code runs now
func (g *Guest) Running() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.conn != nil
}

// Marks a fetch of the extension's secret stores under way until the function it answers runs
func (g *Guest) Fetching() func() {
	g.fetching.Add(1)
	return func() { g.fetching.Add(-1) }
}

// Guests of the extensions of the profile that are on and run code, each started, those that fail to start left with why. None in safe
// mode. Asked through the settings of a request some extension asks as part of its load, those still starting are left starting rather
// than waited for, as they may be waiting on that load. The profile is looked after in the background from then on
func (h *Extensions) Guests(cfg *config.Config) []*Guest {
	return h.started(h.ctx, cfg)
}

// Guests of the profile as Guests answers them, those still starting waited for no longer than the start limit of the profile, the default
// one when it sets none, and not past the context: one still starting then is answered as it stands, and the listeners are told once its
// start ended, as after every start
func (h *Extensions) Settled(ctx context.Context, cfg *config.Config) []*Guest {
	limit := cfg.GetDuration(extensionsconfig.LoadLimit)
	if limit <= 0 {
		limit = extensionsconfig.DefaultLoadLimit
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	defer context.AfterFunc(h.ctx, cancel)()
	return h.started(ctx, cfg)
}

// Guests of the profile that are on and run code, each started side by side and waited for until the context ends
func (h *Extensions) started(ctx context.Context, cfg *config.Config) []*Guest {
	h.attend(cfg.Profile())
	wait := !h.asked(cfg)
	var out []*Guest
	var wg sync.WaitGroup
	for _, e := range h.Active(cfg) {
		if !e.Manifest.Code() {
			continue
		}
		guest := h.guest(cfg.Profile(), e)
		out = append(out, guest)
		wg.Go(func() { guest.ensure(ctx, wait) })
	}
	wg.Wait()
	return out
}

// Key of the context of a request an extension asks as part of a load: one it asks while its own load runs, or one asked as part of a
// call made under such a context, so the extensions it reaches that are still starting, which may be waiting on that load, are not waited
// for
type loadKey struct{}

// Context of a request asked as part of a load
func inLoad(ctx context.Context) context.Context {
	return context.WithValue(ctx, loadKey{}, true)
}

// Whether the context is of a request asked as part of a load
func loading(ctx context.Context) bool {
	return ctx != nil && ctx.Value(loadKey{}) != nil
}

// Marks the settings a request asked as part of a load reads, which reach the guests through registrants that take no context, such as
// those of tools and hooks, until the function it answers runs
func (h *Extensions) asking(cfg *config.Config) func() {
	h.mu.Lock()
	h.askers[cfg]++
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.askers[cfg]--; h.askers[cfg] <= 0 {
			delete(h.askers, cfg)
		}
	}
}

// Whether the settings are those of a request asked as part of a load
func (h *Extensions) asked(cfg *config.Config) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.askers[cfg] > 0
}

// Guests of the profile whose code runs now, by name. None of them is started
func (h *Extensions) Running(profile string) []*Guest {
	out := slices.DeleteFunc(h.Known(profile), func(g *Guest) bool { return !g.Running() })
	slices.SortFunc(out, func(a, b *Guest) int { return strings.Compare(a.extension.Name, b.extension.Name) })
	return out
}

// Guest of the extension of the profile when its code runs now
func (h *Extensions) Runs(profile, name string) (*Guest, bool) {
	h.mu.Lock()
	guest := h.guests[guestKey{profile, name}]
	h.mu.Unlock()
	if guest == nil || !guest.Running() {
		return nil, false
	}
	return guest, true
}

// Guests of the profile the host made, running or not, which keep why they stopped
func (h *Extensions) Known(profile string) []*Guest {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []*Guest
	for key, guest := range h.guests {
		if key.profile == profile {
			out = append(out, guest)
		}
	}
	return out
}

// Guest of an extension of the profile, made the first time. One whose folder changed since is made again
func (h *Extensions) guest(profile string, e *Extension) *Guest {
	key := guestKey{profile, e.Name}
	h.mu.Lock()
	guest := h.guests[key]
	if guest != nil && guest.extension.Record.Digest == e.Record.Digest && guest.extension.Record.Installed.Equal(e.Record.Installed) {
		h.mu.Unlock()
		return guest
	}
	old := guest
	guest = &Guest{host: h, profile: profile, extension: e}
	h.guests[key] = guest
	h.mu.Unlock()
	if old != nil {
		old.Stop()
	}
	return guest
}

// Guest of an extension of the profile that is on, started, false when the profile has no such extension running code
func (h *Extensions) Guest(cfg *config.Config, name string) (*Guest, bool) {
	h.attend(cfg.Profile())
	e, ok := h.Extension(cfg, name)
	if !ok || !e.On || e.Problem != "" || !e.Manifest.Code() || Safe(cfg) {
		return nil, false
	}
	guest := h.guest(cfg.Profile(), e)
	return guest, guest.ensure(h.ctx, !h.asked(cfg)) == nil
}

// Guest of an extension of the profile that is on, started when its code does not run, or why it can't be in a sentence a user reads:
// it is off or gone, safe mode leaves extensions out, or its code did not start
func (h *Extensions) Up(cfg *config.Config, name string) (*Guest, error) {
	if guest, ok := h.Guest(cfg, name); ok {
		return guest, nil
	}
	e, found := h.Extension(cfg, name)
	switch {
	case !found:
		return nil, fmt.Errorf("The extension %s is not installed in this profile.", name)
	case Safe(cfg):
		return nil, fmt.Errorf("The extension %s does not run in safe mode.", e.Title())
	case !e.On:
		return nil, fmt.Errorf("The extension %s is off. Turn it on in /extensions.", e.Title())
	case e.Problem != "":
		return nil, fmt.Errorf("The extension %s can't load: %s", e.Title(), e.Problem)
	}
	for _, known := range h.Known(cfg.Profile()) {
		if known.extension.Name == name && known.Failed() != nil {
			return nil, fmt.Errorf("The extension %s did not start: %w", e.Title(), known.Failed())
		}
	}
	return nil, fmt.Errorf("The extension %s did not start. Its log in /extensions says why.", e.Title())
}

// Starts the extension unless it runs, refusing while it ended too often of late. One start runs at a time, on the host's own context so a
// caller that stops waiting never fails it, and every caller waiting on a start is answered how that start went. Without wait, for a
// request asked as part of a load that the start may be waiting on, a start under way is answered that it is still starting
func (g *Guest) ensure(ctx context.Context, wait bool) error {
	g.mu.Lock()
	switch {
	case g.stopped:
		g.mu.Unlock()
		return errStopped
	case g.conn != nil:
		g.mu.Unlock()
		return nil
	case g.starting == nil:
		now := time.Now()
		g.starts = slices.DeleteFunc(g.starts, func(at time.Time) bool { return now.Sub(at) > startWindow })
		if len(g.starts) >= maxStarts && g.failed != nil {
			err := g.failed
			g.mu.Unlock()
			return err
		}
		g.starts = append(g.starts, now)
		start, abort := context.WithCancel(g.host.ctx)
		g.starting, g.abort = make(chan struct{}), abort
		go g.launch(start, abort, g.starting)
	}
	starting := g.starting
	g.mu.Unlock()
	if !wait {
		return fmt.Errorf("The extension %s is still starting, so it can't answer yet. Ask again once it has started.", g.extension.Name)
	}
	select {
	case <-starting:
	case <-ctx.Done():
		return ctx.Err()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.conn != nil {
		return nil
	}
	return cmp.Or(g.failed, errStopped)
}

// Runs one start, then tells those waiting on it how it went
func (g *Guest) launch(ctx context.Context, abort context.CancelFunc, done chan struct{}) {
	err := g.start(ctx)
	abort()
	g.mu.Lock()
	g.starting, g.abort, g.failed = nil, nil, err
	close(done)
	g.mu.Unlock()
	if err != nil && !errors.Is(err, errStopped) {
		log.Warn().Str("extension", g.extension.Name).Str("profile", g.profile).Err(err).Msg("An extension did not start")
		g.host.changed(g.profile)
	}
}

// Starts the extension's code and loads it. What it asks as part of a load is served as asked as part of a load: a request naming as its
// cause a call made under a load, its own load among them, or one naming no cause while any call of icebath to it that is part of a load
// runs, which is as close as such a request is told
func (g *Guest) start(ctx context.Context) error {
	if ctx.Err() != nil {
		// Ended before it began, by a stop or by the host closing, so no code of it is started for nothing
		return errStopped
	}
	cfg := g.host.Config(g.profile)
	m := g.extension.Manifest
	runtime, ok := g.host.Runtime(m.Runtime)
	if !ok {
		return fmt.Errorf("this icebath build can't run %s extensions", m.Runtime)
	}
	data := g.extension.DataDir(cfg)
	if err := os.MkdirAll(data, 0o700); err != nil {
		return err
	}
	logs, err := openLog(cfg, g.extension, cfg.GetBool(extensionsconfig.Debug))
	if err != nil {
		return err
	}
	process, err := runtime.Start(ctx, Spec{Name: m.Name, Profile: g.profile, Dir: g.extension.Dir, Data: data, Entry: m.Entry,
		Env: g.environ(cfg, data), Launcher: cfg.GetStringSlice(extensionsconfig.Launcher), MemoryMB: m.Limits.MemoryMB,
		CallLimit: time.Duration(m.Limits.CallSeconds) * time.Second, Cache: g.host.cache(cfg), Log: logs})
	if err != nil {
		logs.Close()
		return fmt.Errorf("%s did not start: %w", m.Name, err)
	}
	conn := wire.NewConn(process, process, func(ctx context.Context, frame *protocolv1.Frame) (proto.Message, error) {
		if loading(wire.Cause(ctx)) || frame.GetCause() == 0 && g.loadCalls.Load() > 0 {
			ctx = inLoad(ctx)
		}
		return g.serve(ctx, frame)
	})
	go func() {
		conn.Run(context.WithoutCancel(ctx))
		process.Stop()
		g.ended(conn, process)
	}()
	// The load is a load, so what the extension asks as part of it, naming it as the cause, is too
	load, cancel := context.WithCancel(inLoad(ctx))
	if limit := cfg.GetDuration(extensionsconfig.LoadLimit); limit > 0 {
		cancel()
		load, cancel = context.WithTimeout(inLoad(ctx), limit)
	}
	defer cancel()
	g.mu.Lock()
	seen := g.changes
	g.mu.Unlock()
	var regs protocolv1.Registrations
	g.loadCalls.Add(1)
	err = conn.Call(load, &protocolv1.Frame{Body: &protocolv1.Frame_Load{Load: &protocolv1.Load{Protocol: wire.Version, Name: m.Name,
		Version: m.Version, Dir: g.extension.Dir, Data: data, Profile: g.profile}}}, &regs)
	g.loadCalls.Add(-1)
	if err == nil && regs.GetProtocol() != wire.Version {
		err = fmt.Errorf("it speaks protocol version %d and this icebath speaks %d. Rebuild it with this icebath's extensionsdk",
			regs.GetProtocol(), wire.Version)
	}
	if err != nil {
		process.Stop()
		logs.Close()
		answered, coded := errors.AsType[*wire.Error](err)
		switch {
		case g.isStopped():
			return errStopped
		case errors.Is(err, context.DeadlineExceeded):
			return fmt.Errorf("%s took longer than %s to start", m.Name, limitText(cfg, extensionsconfig.LoadLimit))
		case coded && answered.Code == protocolv1.Code_CODE_UNKNOWN:
			return fmt.Errorf("%s is not compatible with this icebath's loader: %w. Rebuild it with this icebath's extensionsdk", m.Name, err)
		case coded && answered.Code == protocolv1.Code_CODE_DENIED:
			return fmt.Errorf("%s refused to load: %w", m.Name, err)
		}
		return fmt.Errorf("%s failed as it loaded: %w", m.Name, err)
	}
	g.mu.Lock()
	if g.stopped {
		// Stopped while it loaded, so it ends at once rather than run with nothing that ever stops it
		g.mu.Unlock()
		unload(conn, process, logs)
		return errStopped
	}
	select {
	case <-conn.Done():
		// Ended right after it loaded, before it was held, so what lets go of its code once it ends found nothing to let go of
		g.mu.Unlock()
		logs.Close()
		return fmt.Errorf("%s stopped as it started: %w", m.Name, cmp.Or(process.Err(), errors.New("it ended on its own")))
	default:
	}
	g.process, g.conn, g.log = process, conn, logs
	if g.changes == seen {
		g.regs = g.host.accepted(g.extension, regs.GetRegistrations())
	}
	g.mu.Unlock()
	g.host.changed(g.profile)
	return nil
}

func (g *Guest) isStopped() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.stopped
}

// Variables the host sets for an extension's program: the extension it runs as, its folder and its own data folder
const (
	nameVariable = "ICEBATH_EXTENSION_NAME"
	dirVariable  = "ICEBATH_EXTENSION_DIR"
	dataVariable = "ICEBATH_EXTENSION_DATA"
)

// Environment of an extension's program: what a command of the profile gets, none of its credentials, with what keeps an icebath it runs
// on its profile and what says which extension it runs as
func (g *Guest) environ(cfg *config.Config, data string) []string {
	return proc.Environ(g.host.terminal.ChildEnv(cfg, map[string]string{nameVariable: g.extension.Name, dirVariable: g.extension.Dir,
		dataVariable: data}))
}

// Lets go of an extension's code that ended, so the next need starts it again
func (g *Guest) ended(conn *wire.Conn, process Process) {
	g.mu.Lock()
	if g.conn != conn {
		g.mu.Unlock()
		return
	}
	g.conn, g.process = nil, nil
	logs := g.log
	g.log = nil
	stopped := g.stopped
	if !stopped {
		g.failed = fmt.Errorf("%s stopped: %w", g.extension.Name, cmp.Or(process.Err(), errors.New("it ended on its own")))
	}
	g.mu.Unlock()
	if logs != nil {
		logs.Close()
	}
	if !stopped {
		log.Warn().Str("extension", g.extension.Name).Str("profile", g.profile).Err(process.Err()).Msg("An extension stopped")
		g.host.changed(g.profile)
	}
}

// Ends the extension's code after its unload, never to start it again. A start under way is ended first and waited for, so nothing of it
// runs once this returns
func (g *Guest) Stop() error {
	g.mu.Lock()
	g.stopped = true
	abort, starting := g.abort, g.starting
	g.mu.Unlock()
	if abort != nil {
		abort()
		<-starting
	}
	g.mu.Lock()
	conn, process, logs := g.conn, g.process, g.log
	g.conn, g.process, g.log = nil, nil, nil
	g.mu.Unlock()
	if conn == nil {
		return nil
	}
	return unload(conn, process, logs)
}

// Ends an extension's code after its unload, given the time it gets for it, and closes its log
func unload(conn *wire.Conn, process Process, logs *logWriter) error {
	ctx, cancel := context.WithTimeout(context.Background(), unloadGrace)
	defer cancel()
	conn.Call(ctx, &protocolv1.Frame{Body: &protocolv1.Frame_Unload{Unload: &protocolv1.Unload{}}}, nil)
	err := process.Stop()
	if logs != nil {
		logs.Close()
	}
	return err
}

// Asks a registration of the extension, starting it first when it does not run, the answer read into result unless it is nil. The call
// ends once the limit given runs out, the extension's call limit for none. Asked as part of a load, an extension still starting is answered
// that it is rather than waited for
func (g *Guest) Call(ctx context.Context, kind, key string, request, result proto.Message, limit time.Duration) error {
	if err := g.ensure(ctx, !loading(ctx)); err != nil {
		return err
	}
	return g.Ask(ctx, kind, key, request, result, limit)
}

// Asks a registration of the extension while it runs, never starting it, as Call does otherwise
func (g *Guest) Ask(ctx context.Context, kind, key string, request, result proto.Message, limit time.Duration) error {
	g.mu.Lock()
	conn := g.conn
	g.mu.Unlock()
	if conn == nil {
		return fmt.Errorf("%s is not running", g.extension.Name)
	}
	asked, err := anypb.New(request)
	if err != nil {
		return err
	}
	if limit <= 0 {
		limit = time.Duration(g.extension.Manifest.Limits.CallSeconds) * time.Second
	}
	call, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if loading(ctx) {
		g.loadCalls.Add(1)
		defer g.loadCalls.Add(-1)
	}
	err = conn.Call(call, &protocolv1.Frame{Body: &protocolv1.Frame_Call{Call: &protocolv1.Call{Kind: kind, Key: key, Request: asked}}}, result)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		g.host.silence(g, kind)
		return fmt.Errorf("%s did not answer within %s", g.extension.Name, limit)
	}
	// What the extension answered of the call, by its code, the code kept for whoever reads the failure
	if answered, ok := errors.AsType[*wire.Error](err); ok {
		switch answered.Code {
		case protocolv1.Code_CODE_DENIED:
			return fmt.Errorf("%s refused it: %w", g.extension.Name, err)
		case protocolv1.Code_CODE_UNKNOWN:
			return fmt.Errorf("%s has nothing that answers it: %w", g.extension.Name, err)
		}
		return fmt.Errorf("%s failed: %w", g.extension.Name, err)
	}
	return err
}

// What an extension writes to its standard error, a whole line at a time: masked into its file of the profile's logs folder, which is
// written as every log of icebath is and has each start marked in it, and said in the log of icebath at debug level, or as warnings while
// extensions.debug is on
type logWriter struct {
	extension string
	debug     bool
	file      *logx.File
	mu        sync.Mutex
	rest      []byte
}

// File of the log of an extension's starts, in the logs folder of the profile
func LogPath(cfg *config.Config, name string) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "logs", "extensions", name+".log")
}

// Log of an extension's start, in the logs folder of the profile or its own, the start marked in it
func openLog(cfg *config.Config, e *Extension, debug bool) (*logWriter, error) {
	file := logs.File(cfg, e.LogFile(cfg)).Within(cfg.ProfileDir(cfg.Profile()))
	if _, err := file.Write(fmt.Appendf(nil, "Started %s\n", time.Now().Format(time.RFC3339))); err != nil {
		return nil, err
	}
	return &logWriter{extension: e.Name, debug: debug, file: file}, nil
}

// One line the extension wrote: masked into its file, and said in the log of icebath
func (w *logWriter) line(line string) {
	line = strings.TrimRight(line, "\r")
	w.file.Write([]byte(redact.Logged(line) + "\n"))
	if line = strings.TrimSpace(line); line == "" {
		return
	}
	if w.debug {
		log.Warn().Str("extension", w.extension).Msg(line)
	} else {
		log.Debug().Str("extension", w.extension).Msg(line)
	}
}

func (w *logWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return len(data), nil
	}
	w.rest = append(w.rest, data...)
	taken := 0
	for {
		at := bytes.IndexByte(w.rest[taken:], '\n')
		if at < 0 {
			break
		}
		w.line(string(w.rest[taken : taken+at]))
		taken += at + 1
	}
	if len(w.rest)-taken > logLine {
		// A line that never ends is written in parts, so what the extension writes is never held whole
		w.line(string(w.rest[taken:]))
		taken = len(w.rest)
	}
	w.rest = append(w.rest[:0], w.rest[taken:]...)
	return len(data), nil
}

// Writes what the extension left without a line break as a line, and closes the file
func (w *logWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	if len(w.rest) > 0 {
		w.line(string(w.rest))
		w.rest = nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

// Stops an extension's code and starts it again at once, its failures of late forgotten
func (h *Extensions) Restart(cfg *config.Config, name string) error {
	if err := h.stopOne(cfg.Profile(), name); err != nil {
		return err
	}
	if _, ok := h.Guest(cfg, name); ok {
		h.changed(cfg.Profile())
		return nil
	}
	e, found := h.Extension(cfg, name)
	switch {
	case !found:
		return fmt.Errorf("No extension is called %s.", name)
	case !e.On:
		return fmt.Errorf("%s is off.", name)
	case e.Problem != "":
		return errors.New(e.Problem)
	case !e.Manifest.Code():
		return fmt.Errorf("%s has no code to run.", name)
	}
	for _, guest := range h.Known(cfg.Profile()) {
		if guest.extension.Name == name && guest.Failed() != nil {
			return guest.Failed()
		}
	}
	return fmt.Errorf("%s did not start.", name)
}
