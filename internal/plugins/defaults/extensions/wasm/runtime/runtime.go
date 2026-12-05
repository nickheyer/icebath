// Package runtime runs extensions of the form wasm: a WebAssembly module of the extension's folder built with the extensionsdk for wasip1,
// run inside icebath with no files, network or variables of its own, reaching only what its grants allow through the requests of the
// protocol
package runtime

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Functions a module of the extensionsdk exports for icebath to call
var exports = []string{"_initialize", "icebath_alloc", "icebath_call", "icebath_free"}

// Most pages of memory a module of 32 bit addresses has, 64 KiB each
const maxPages = 1 << 16

var errStopped = errors.New("stopped")

func Register(registry *extensions.Registry) {
	registry.Register(extensions.Parts{Run: []extensions.Runtime{module{}}})
}

type module struct{}

func (module) Name() string { return extensions.Wasm }

// Compiled code of the profile's modules its cache holds open, nil when it can't be made, which leaves the module compiled again
func compilation(cache *extensions.Cache) wazero.CompilationCache {
	if cache == nil {
		return nil
	}
	held := cache.Hold(func(dir string) (any, func() error, error) {
		compiled, err := wazero.NewCompilationCacheWithDir(dir)
		if err != nil {
			return nil, nil, err
		}
		return compiled, func() error { return compiled.Close(context.Background()) }, nil
	})
	compiled, _ := held.(wazero.CompilationCache)
	return compiled
}

// Compiles and starts the module, joined to icebath through pipes of frames
func (module) Start(_ context.Context, spec extensions.Spec) (extensions.Process, error) {
	if len(spec.Entry) == 0 {
		return nil, errors.New("it names no module")
	}
	code, err := os.ReadFile(filepath.Join(spec.Dir, filepath.FromSlash(spec.Entry[0])))
	if err != nil {
		return nil, fmt.Errorf("its module %s can't be read: %w", spec.Entry[0], err)
	}
	logs := spec.Log
	if logs == nil {
		logs = io.Discard
	}
	g := &guest{replies: map[int64]chan *protocolv1.Frame{}, active: map[int64]bool{}, gone: map[int64]bool{}, held: map[uint32][]byte{},
		ready: make(chan struct{}, 1), done: make(chan struct{})}
	g.ctx, g.cancel = context.WithCancelCause(context.Background())
	g.budget = budget{limit: spec.CallLimit, expired: func() {
		g.cancel(fmt.Errorf("it ran longer than its call limit of %s", spec.CallLimit))
	}}
	settings := wazero.NewRuntimeConfig().WithCloseOnContextDone(true)
	if spec.MemoryMB > 0 {
		settings = settings.WithMemoryLimitPages(uint32(min(spec.MemoryMB*16, maxPages)))
	}
	if cache := compilation(spec.Cache); cache != nil {
		settings = settings.WithCompilationCache(cache)
	}
	g.runtime = wazero.NewRuntimeWithConfig(g.ctx, settings)
	fail := func(err error) (extensions.Process, error) {
		g.cancel(err)
		g.runtime.Close(context.Background())
		return nil, err
	}
	if _, err := wasi_snapshot_preview1.Instantiate(g.ctx, g.runtime); err != nil {
		return fail(err)
	}
	if _, err := g.runtime.NewHostModuleBuilder("icebath").
		NewFunctionBuilder().WithFunc(g.hostCall).Export("host_call").
		NewFunctionBuilder().WithFunc(g.hostRead).Export("host_read").
		NewFunctionBuilder().WithFunc(g.hostCancelled).Export("cancelled").
		Instantiate(g.ctx); err != nil {
		return fail(err)
	}
	compiled, err := g.runtime.CompileModule(g.ctx, code)
	if err != nil {
		return fail(fmt.Errorf("its module %s does not compile: %w", spec.Entry[0], err))
	}
	for _, name := range exports {
		if _, ok := compiled.ExportedFunctions()[name]; !ok {
			return fail(fmt.Errorf("its module %s does not export %s. Build it from Go that imports the extensionsdk with GOOS=wasip1 GOARCH=wasm "+
				"go build -buildmode=c-shared", spec.Entry[0], name))
		}
	}
	g.budget.begin()
	g.module, err = g.runtime.InstantiateModule(g.ctx, compiled, wazero.NewModuleConfig().WithName(spec.Name).
		WithStartFunctions("_initialize").WithStdout(logs).WithStderr(logs).
		WithSysWalltime().WithSysNanotime().WithSysNanosleep().WithRandSource(rand.Reader))
	g.budget.pause()
	if err != nil {
		if cause := context.Cause(g.ctx); cause != nil {
			err = cause
		}
		return fail(fmt.Errorf("its module %s failed to start: %w", spec.Entry[0], err))
	}
	g.fromGuest, g.toHost = io.Pipe()
	g.fromHost, g.toGuest = io.Pipe()
	go g.route()
	go g.loop()
	return g, nil
}

// One module as it runs, every call into it made by the one goroutine that owns it
type guest struct {
	runtime  wazero.Runtime
	module   api.Module
	levels   []calls
	depth    int
	ctx      context.Context
	cancel   context.CancelCauseFunc
	budget   budget
	writeMu  sync.Mutex
	mu       sync.Mutex
	queue    []*protocolv1.Frame
	ready    chan struct{}
	replies  map[int64]chan *protocolv1.Frame
	active   map[int64]bool
	gone     map[int64]bool
	held     map[uint32][]byte
	tokens   uint32
	done     chan struct{}
	err      error
	stopping bool
	// Frames of the module icebath reads, and those icebath sends it
	fromGuest *io.PipeReader
	toHost    *io.PipeWriter
	fromHost  *io.PipeReader
	toGuest   *io.PipeWriter
}

// Exported functions for one depth of nested calls, each call engine serving one call at a time
type calls struct {
	alloc, call, free api.Function
}

func (g *guest) Read(data []byte) (int, error)  { return g.fromGuest.Read(data) }
func (g *guest) Write(data []byte) (int, error) { return g.toGuest.Write(data) }
func (g *guest) Done() <-chan struct{}          { return g.done }

func (g *guest) Err() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.err
}

func (g *guest) Stop() error {
	g.mu.Lock()
	g.stopping = true
	g.mu.Unlock()
	g.cancel(errStopped)
	<-g.done
	return nil
}

// Reads the frames of icebath until it closes them or the module stopped
func (g *guest) route() {
	reader := bufio.NewReaderSize(g.fromHost, 1<<16)
	for {
		frame := &protocolv1.Frame{}
		if wire.Read(reader, frame) != nil {
			break
		}
		g.accept(frame)
	}
	g.cancel(errStopped)
}

// A reply goes to the call of the module waiting for it, a cancel drops its request when it waits its turn or marks it gone while it runs,
// and anything else is queued for the module
func (g *guest) accept(frame *protocolv1.Frame) {
	id := frame.GetId()
	g.mu.Lock()
	defer g.mu.Unlock()
	switch body := frame.GetBody().(type) {
	case *protocolv1.Frame_Reply:
		if reply := g.replies[id]; reply != nil {
			delete(g.replies, id)
			reply <- frame
		}
		return
	case *protocolv1.Frame_Cancel:
		cancelled := body.Cancel.GetId()
		if !g.active[cancelled] {
			return
		}
		if at := slices.IndexFunc(g.queue, func(queued *protocolv1.Frame) bool { return queued.GetId() == cancelled }); at >= 0 {
			g.queue = slices.Delete(g.queue, at, at+1)
			delete(g.active, cancelled)
			return
		}
		g.gone[cancelled] = true
		return
	}
	if id != 0 {
		g.active[id] = true
	}
	g.queue = append(g.queue, frame)
	select {
	case g.ready <- struct{}{}:
	default:
	}
}

func (g *guest) pop() (*protocolv1.Frame, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.queue) == 0 {
		return nil, false
	}
	frame := g.queue[0]
	g.queue = g.queue[1:]
	return frame, true
}

// Owns the module, running icebath's requests one at a time until it is stopped
func (g *guest) loop() {
	for g.ctx.Err() == nil {
		if frame, ok := g.pop(); ok {
			g.budget.begin()
			g.run(frame)
			g.budget.pause()
			continue
		}
		select {
		case <-g.ready:
		case <-g.ctx.Done():
		}
	}
	cause := context.Cause(g.ctx)
	g.mu.Lock()
	if !g.stopping && !errors.Is(cause, errStopped) {
		g.err = cause
	}
	g.mu.Unlock()
	g.runtime.Close(context.Background())
	g.toHost.CloseWithError(io.EOF)
	g.fromHost.Close()
	close(g.done)
}

// Runs one frame of icebath in the module and sends its reply
func (g *guest) run(frame *protocolv1.Frame) {
	id := frame.GetId()
	data, err := proto.Marshal(frame)
	var reply []byte
	if err == nil {
		reply, err = g.invoke(data)
	}
	g.mu.Lock()
	delete(g.active, id)
	delete(g.gone, id)
	g.mu.Unlock()
	if err != nil {
		g.cancel(err)
		return
	}
	if id == 0 {
		return
	}
	// A request is always answered, so its caller never waits on a module that gave nothing back
	answer := &protocolv1.Frame{}
	switch {
	case reply == nil:
		answer = wire.Reply(id, nil, errors.New("its module gave no answer"))
	case proto.Unmarshal(reply, answer) != nil || answer.GetId() != id || answer.GetReply() == nil:
		answer = wire.Reply(id, nil, errors.New("its module answered with a frame that does not read"))
	}
	if err := g.send(answer); errors.Is(err, wire.ErrTooLarge) {
		g.send(wire.Reply(id, nil, fmt.Errorf("the answer is too large: %w", err)))
	}
}

func (g *guest) send(frame *protocolv1.Frame) error {
	g.writeMu.Lock()
	defer g.writeMu.Unlock()
	return wire.Write(g.toHost, frame)
}

// Copies a frame into the module's memory, calls it and copies its reply out
func (g *guest) invoke(frame []byte) ([]byte, error) {
	if g.depth == len(g.levels) {
		g.levels = append(g.levels, calls{alloc: g.module.ExportedFunction("icebath_alloc"), call: g.module.ExportedFunction("icebath_call"),
			free: g.module.ExportedFunction("icebath_free")})
	}
	f := g.levels[g.depth]
	g.depth++
	defer func() { g.depth-- }()
	res, err := f.alloc.Call(g.ctx, uint64(len(frame)))
	if err != nil {
		return nil, err
	}
	ptr := uint32(res[0])
	if !g.module.Memory().Write(ptr, frame) {
		return nil, errors.New("it gave a buffer outside its memory")
	}
	res, err = f.call.Call(g.ctx, uint64(ptr), uint64(len(frame)))
	if err != nil {
		return nil, err
	}
	if res[0] == 0 {
		return nil, nil
	}
	at, size := uint32(res[0]>>32), uint32(res[0])
	view, ok := g.module.Memory().Read(at, size)
	if !ok {
		return nil, errors.New("it gave a reply outside its memory")
	}
	reply := append([]byte(nil), view...)
	if _, err := f.free.Call(g.ctx, uint64(at)); err != nil {
		return nil, err
	}
	return reply, nil
}

// Sends one request of the module to icebath and waits for the reply, running icebath's requests that come meanwhile. A notice is sent
// and answered with nothing
func (g *guest) hostCall(_ context.Context, mod api.Module, ptr, size uint32) uint64 {
	view, ok := mod.Memory().Read(ptr, size)
	if !ok {
		return 0
	}
	frame := &protocolv1.Frame{}
	if proto.Unmarshal(view, frame) != nil {
		return 0
	}
	id := frame.GetId()
	if id == 0 {
		g.send(frame)
		return 0
	}
	reply := make(chan *protocolv1.Frame, 1)
	g.mu.Lock()
	g.replies[id] = reply
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.replies, id)
		g.mu.Unlock()
	}()
	g.budget.pause()
	defer g.budget.resume()
	if err := g.send(frame); err != nil {
		return g.hold(wire.Reply(id, nil, err))
	}
	for g.ctx.Err() == nil {
		select {
		case answer := <-reply:
			return g.hold(answer)
		default:
		}
		if queued, ok := g.pop(); ok {
			g.budget.resume()
			g.run(queued)
			g.budget.pause()
			continue
		}
		select {
		case answer := <-reply:
			return g.hold(answer)
		case <-g.ready:
		case <-g.ctx.Done():
		}
	}
	return 0
}

// Keeps a reply until the module reads it, answering its token and length packed, zero when it does not encode
func (g *guest) hold(reply *protocolv1.Frame) uint64 {
	data, err := proto.Marshal(reply)
	if err != nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.tokens++
	g.held[g.tokens] = data
	return uint64(g.tokens)<<32 | uint64(uint32(len(data)))
}

// Copies a reply held into the buffer the module made for it
func (g *guest) hostRead(_ context.Context, mod api.Module, token, ptr uint32) {
	g.mu.Lock()
	data := g.held[token]
	delete(g.held, token)
	g.mu.Unlock()
	mod.Memory().Write(ptr, data)
}

// Whether the caller of a request the module serves went away
func (g *guest) hostCancelled(_ context.Context, _ api.Module, id uint64) uint32 {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.gone[int64(id)] {
		return 1
	}
	return 0
}

// Time one request of icebath may spend running inside the module, the time it waits in calls to icebath left out
type budget struct {
	mu      sync.Mutex
	limit   time.Duration
	left    time.Duration
	since   time.Time
	timer   *time.Timer
	expired func()
}

func (b *budget) begin() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.left = b.limit
	b.start()
}

func (b *budget) resume() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.start()
}

func (b *budget) pause() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
		b.left = max(b.left-time.Since(b.since), 0)
	}
}

// Runs the clock down from now, never for a module with no call limit
func (b *budget) start() {
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	if b.limit <= 0 {
		return
	}
	b.since = time.Now()
	b.timer = time.AfterFunc(b.left, b.expired)
}
