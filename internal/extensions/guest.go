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
	"github.com/spf13/cast"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/logx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Crash-loop backoff limit, unload grace timeout, and max buffered stderr line size.
const (
	maxStarts   = 3
	startWindow = 5 * time.Minute
	unloadGrace = 3 * time.Second
	logLine     = 64 << 10
)

var errStopped = errors.New("extension stopped")

// Guest manages a running extension process for one profile, restarting on crashes up to maxStarts within startWindow.
type Guest struct {
	host      *Extensions
	profile   string
	extension *Extension
	mu        sync.Mutex
	process   Process
	conn      *wire.Conn
	regs      []*protocolv1.Registration
	// Incremented on Changed frames so an in-flight Load response does not overwrite newer registrations.
	changes int
	// Closed when the current launch attempt finishes; abort cancels it early.
	starting chan struct{}
	abort    context.CancelFunc
	// Active host-to-guest calls originated during Load; untagged guest requests during this time are treated as part of loading to avoid deadlocks.
	loadCalls atomic.Int32
	// Most recent startup or exit error and recent start timestamps.
	failed error
	starts []time.Time
	// True after Stop so the guest does not auto-restart.
	stopped bool
	// Active secret store fetches; while > 0, guest reads config without secret stores to avoid recursion.
	fetching atomic.Int32
	// Stderr log writer, closed on stop.
	log *logWriter
}

// Extension returns the Extension metadata for this guest.
func (g *Guest) Extension() *Extension { return g.extension }

// Profile returns the profile name for this guest.
func (g *Guest) Profile() string { return g.profile }

// Registrations returns the capabilities registered by this guest.
func (g *Guest) Registrations() []*protocolv1.Registration {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.regs
}

// Failed returns the most recent start or exit error, or nil if running or not yet started.
func (g *Guest) Failed() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.failed
}

// Held returns an error if the guest is intentionally stopped or crash-looping, or nil if it can be started.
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

// Running reports whether the guest currently has an active connection.
func (g *Guest) Running() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.conn != nil
}

// Fetching marks an active secret-store fetch for this guest until the returned callback runs.
func (g *Guest) Fetching() func() {
	g.fetching.Add(1)
	return func() { g.fetching.Add(-1) }
}

// Guests ensures all enabled code extensions for cfg's profile are started, or returns nil in safe mode.
func (h *Extensions) Guests(cfg *config.Config) []*Guest {
	return h.started(h.ctx, cfg)
}

// Settled starts all enabled code extensions for cfg's profile, waiting up to the profile's LoadLimit (or ctx cancellation).
// Extensions still starting when the timeout expires are returned as-is; listeners are notified when they finish starting.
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

// started launches all enabled code extensions for cfg's profile concurrently and waits until ctx completes.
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

// loadKey marks contexts belonging to an extension Load call chain so dependent lookups do not deadlock waiting on starting guests.
type loadKey struct{}

// inLoad marks ctx as executing inside an extension load call chain.
func inLoad(ctx context.Context) context.Context {
	return context.WithValue(ctx, loadKey{}, true)
}

// loading reports whether ctx is inside an extension load call chain.
func loading(ctx context.Context) bool {
	return ctx != nil && ctx.Value(loadKey{}) != nil
}

// asking increments the active load-request count for cfg until the returned callback runs.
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

// asked reports whether cfg is currently used by an in-flight extension load request.
func (h *Extensions) asked(cfg *config.Config) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.askers[cfg] > 0
}

// Running returns currently running guests for profile sorted by extension name, without starting stopped extensions.
func (h *Extensions) Running(profile string) []*Guest {
	out := slices.DeleteFunc(h.Known(profile), func(g *Guest) bool { return !g.Running() })
	slices.SortFunc(out, func(a, b *Guest) int { return strings.Compare(a.extension.Name, b.extension.Name) })
	return out
}

// Runs returns the guest for profile and name if it is currently running.
func (h *Extensions) Runs(profile, name string) (*Guest, bool) {
	h.mu.Lock()
	guest := h.guests[guestKey{profile, name}]
	h.mu.Unlock()
	if guest == nil || !guest.Running() {
		return nil, false
	}
	return guest, true
}

// Known returns all guest handles tracked for profile, whether running or stopped.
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

// guest returns the Guest for profile and e, replacing any existing guest if the extension install digest or timestamp changed.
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

// Guest returns a running Guest for the named enabled extension in cfg's profile, starting it if needed.
func (h *Extensions) Guest(cfg *config.Config, name string) (*Guest, bool) {
	h.attend(cfg.Profile())
	e, ok := h.Extension(cfg, name)
	if !ok || !e.On || e.Problem != "" || !e.Manifest.Code() || Safe(cfg) {
		return nil, false
	}
	guest := h.guest(cfg.Profile(), e)
	return guest, guest.ensure(h.ctx, !h.asked(cfg)) == nil
}

// Up returns a running Guest for name or a user-facing error explaining why it cannot run.
func (h *Extensions) Up(cfg *config.Config, name string) (*Guest, error) {
	if guest, ok := h.Guest(cfg, name); ok {
		return guest, nil
	}
	e, found := h.Extension(cfg, name)
	switch {
	case !found:
		return nil, fmt.Errorf("Extension %s is not installed in this profile.", name)
	case Safe(cfg):
		return nil, fmt.Errorf("Extension %s does not run in safe mode.", e.Title())
	case !e.On:
		return nil, fmt.Errorf("Extension %s is disabled. Enable it with /extensions on %s.", e.Title(), e.Name)
	case e.Problem != "":
		return nil, fmt.Errorf("Extension %s cannot load: %s", e.Title(), e.Problem)
	case !e.Manifest.Code():
		return nil, fmt.Errorf("Extension %s runs no code of its own.", e.Title())
	}
	for _, known := range h.Known(cfg.Profile()) {
		if known.extension.Name == name && known.Failed() != nil {
			return nil, fmt.Errorf("Extension %s failed to start: %w", e.Title(), known.Failed())
		}
	}
	return nil, fmt.Errorf("Extension %s failed to start. Run /extensions doctor to find out why.", e.Title())
}

// ensure starts the guest if not running, coalescing concurrent start attempts and blocking until started unless wait is false.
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
		return fmt.Errorf("extension %s is still starting; try again after startup completes", g.extension.Name)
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

// launch runs start and broadcasts the result to waiters.
func (g *Guest) launch(ctx context.Context, abort context.CancelFunc, done chan struct{}) {
	err := g.start(ctx)
	abort()
	g.mu.Lock()
	g.starting, g.abort, g.failed = nil, nil, err
	close(done)
	g.mu.Unlock()
	if err != nil && !errors.Is(err, errStopped) {
		log.Warn().Str("extension", g.extension.Name).Str("profile", g.profile).Err(err).Msg("Failed to start extension")
		g.host.changed(g.profile)
	}
}

// start launches the extension process and sends the Load handshake, propagating load-chain context to prevent startup deadlocks.
func (g *Guest) start(ctx context.Context) error {
	if ctx.Err() != nil {
		// Aborted before process launch by Stop or host shutdown.
		return errStopped
	}
	cfg := g.host.Config(g.profile)
	m := g.extension.Manifest
	runtime, ok := g.host.Runtime(m.Runtime)
	if !ok {
		return fmt.Errorf("this icebath build does not support %s extensions", m.Runtime)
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
		Env: g.environ(cfg, data), Launcher: launcherOf(cfg), MemoryMB: m.Limits.MemoryMB,
		CallLimit: time.Duration(m.Limits.CallSeconds) * time.Second, Cache: g.host.cache(cfg), Log: logs})
	if err != nil {
		logs.Close()
		return fmt.Errorf("%s failed to start: %w", m.Name, err)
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
	// Tag the Load context so requests made during Load propagate the load chain.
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
		err = fmt.Errorf("uses protocol version %d, but this icebath requires %d; rebuild with this version's extensionsdk",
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
			return fmt.Errorf("%s exceeded the %s startup timeout", m.Name, limitText(cfg, extensionsconfig.LoadLimit))
		case coded && answered.Code == protocolv1.Code_CODE_UNKNOWN:
			return fmt.Errorf("%s is incompatible with this icebath loader: %w; rebuild with this version's extensionsdk", m.Name, err)
		case coded && answered.Code == protocolv1.Code_CODE_DENIED:
			return fmt.Errorf("%s refused to load: %w", m.Name, err)
		}
		return fmt.Errorf("%s failed to load: %w", m.Name, err)
	}
	g.mu.Lock()
	if g.stopped {
		// Stopped mid-load; unload immediately instead of leaking a running process.
		g.mu.Unlock()
		unload(conn, process, logs)
		return errStopped
	}
	select {
	case <-conn.Done():
		// Exited immediately after Load before registration completed.
		g.mu.Unlock()
		process.Stop()
		logs.Close()
		return fmt.Errorf("%s exited during startup: %w", m.Name, cmp.Or(process.Err(), errors.New("unexpected exit")))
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

// Extension environment variables injected into extension child processes.
const (
	nameVariable = "ICEBATH_EXTENSION_NAME"
	dirVariable  = "ICEBATH_EXTENSION_DIR"
	dataVariable = "ICEBATH_EXTENSION_DATA"
)

// environ builds the child process environment without credentials, adding extension identity and directory variables.
func (g *Guest) environ(cfg *config.Config, data string) []string {
	return proc.Environ(g.host.terminal.ChildEnv(cfg, map[string]string{nameVariable: g.extension.Name, dirVariable: g.extension.Dir,
		dataVariable: data}))
}

// ended cleans up after an unexpected extension exit so the next call can restart it.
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
		g.failed = fmt.Errorf("%s exited: %w", g.extension.Name, cmp.Or(process.Err(), errors.New("unexpected exit")))
	}
	g.mu.Unlock()
	// Handles of messages the process posted die with it.
	g.host.posts.forget(g.profile, g.extension.Name)
	if logs != nil {
		logs.Close()
	}
	if !stopped {
		log.Warn().Str("extension", g.extension.Name).Str("profile", g.profile).Err(process.Err()).Msg("Extension exited unexpectedly")
		g.host.changed(g.profile)
	}
}

// Stop sends an unload notification and stops the extension process, preventing future auto-restarts.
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

// unload sends an unload frame with a grace timeout, stops the process, and closes the log file.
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

// Call invokes a registered handler on the extension, starting it first if needed unless ctx is inside a load chain.
func (g *Guest) Call(ctx context.Context, kind, key string, request, result proto.Message, limit time.Duration) error {
	if err := g.ensure(ctx, !loading(ctx)); err != nil {
		return err
	}
	return g.Ask(ctx, kind, key, request, result, limit)
}

// Ask invokes a registered handler on an already-running extension without starting it.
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
		return fmt.Errorf("%s timed out after %s", g.extension.Name, limit)
	}
	// Preserve the wire.Error while adding user-facing context for the error code.
	if answered, ok := errors.AsType[*wire.Error](err); ok {
		switch answered.Code {
		case protocolv1.Code_CODE_DENIED:
			return fmt.Errorf("%s denied the request: %w", g.extension.Name, err)
		case protocolv1.Code_CODE_UNKNOWN:
			return fmt.Errorf("%s does not handle that request: %w", g.extension.Name, err)
		}
		return fmt.Errorf("%s failed: %w", g.extension.Name, err)
	}
	return err
}

// logWriter streams extension stderr lines to a redacted log file and forwards them to the main log.
type logWriter struct {
	extension string
	debug     bool
	file      *logx.File
	mu        sync.Mutex
	rest      []byte
}

// LogPath returns the default extension log file path for name in cfg's profile.
func LogPath(cfg *config.Config, name string) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "logs", "extensions", name+".log")
}

// openLog opens the extension's stderr log file and writes a startup timestamp header.
func openLog(cfg *config.Config, e *Extension, debug bool) (*logWriter, error) {
	file := logs.File(cfg, e.LogFile(cfg)).Within(cfg.ProfileDir(cfg.Profile()))
	if _, err := file.Write(fmt.Appendf(nil, "Started %s\n", time.Now().Format(time.RFC3339))); err != nil {
		return nil, err
	}
	return &logWriter{extension: e.Name, debug: debug, file: file}, nil
}

// line writes one redacted line to the extension log file and emits it to the main logger.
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
		// Flush oversized lines without waiting for a newline to bound buffer memory.
		w.line(string(w.rest[taken:]))
		taken = len(w.rest)
	}
	w.rest = append(w.rest[:0], w.rest[taken:]...)
	return len(data), nil
}

// Close flushes any trailing partial line and closes the log file.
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

// Restart stops an extension, clears its crash history, and immediately starts it again.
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
		return fmt.Errorf("Extension %s is not installed.", name)
	case !e.On:
		return fmt.Errorf("%s is disabled.", name)
	case e.Problem != "":
		return errors.New(e.Problem)
	case !e.Manifest.Code():
		return fmt.Errorf("%s does not have executable code.", name)
	}
	for _, guest := range h.Known(cfg.Profile()) {
		if guest.extension.Name == name && guest.Failed() != nil {
			return guest.Failed()
		}
	}
	return fmt.Errorf("%s failed to start.", name)
}

// launcherOf returns the command extensions of cfg's profile start under. A profile a plugin runs elsewhere takes it only from an
// administrator's pin: that backend writes the profile's own config, so a launcher written there never runs on this host.
func launcherOf(cfg *config.Config) []string {
	if cfg.Away() == nil {
		return cfg.GetStringSlice(extensionsconfig.Launcher)
	}
	pin, _ := cfg.Pinned(extensionsconfig.Launcher)
	return cast.ToStringSlice(pin)
}
