// Package runtime runs WebAssembly extensions compiled for wasip1 with extensionsdk.
// Modules execute in a sandboxed wazero instance with no direct filesystem, network, or environment access, communicating solely through protocol RPCs.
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

	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// exports lists the required WebAssembly functions exported by extensionsdk modules.
var exports = []string{"_initialize", "icebath_alloc", "icebath_call", "icebath_free"}

// maxPages is the maximum 32-bit WebAssembly memory limit (64 KiB pages).
const maxPages = 1 << 16

var (
	errStopped      = errors.New("stopped")
	errInitHostCall = errors.New("Host calls are not available while the module initializes. Call the host from Load instead.")
)

func Register(registry *extensions.Registry) {
	registry.Register(extensions.Parts{Run: []extensions.Runtime{module{}}})
}

type module struct{}

func (module) Name() string { return extensions.Wasm }

// compilation opens a persistent wazero compilation cache directory, or returns nil if unavailable.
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

// Start compiles and instantiates a WebAssembly module and connects it to the protocol frame pipes.
func (module) Start(_ context.Context, spec extensions.Spec) (extensions.Process, error) {
	if len(spec.Entry) == 0 {
		return nil, errors.New("missing wasm module entry")
	}
	code, err := os.ReadFile(filepath.Join(spec.Dir, filepath.FromSlash(spec.Entry[0])))
	if err != nil {
		return nil, fmt.Errorf("cannot read wasm module %s: %w", spec.Entry[0], err)
	}
	logs := spec.Log
	if logs == nil {
		logs = io.Discard
	}
	g := &guest{callLimit: spec.CallLimit, replies: map[int64]chan *protocolv1.Frame{}, active: map[int64]bool{}, gone: map[int64]bool{},
		held: map[uint32][]byte{}, ready: make(chan struct{}, 1), done: make(chan struct{})}
	g.ctx, g.cancel = context.WithCancelCause(context.Background())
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
		if g.toHost != nil {
			g.toHost.Close()
			g.fromGuest.Close()
		}
		if g.toGuest != nil {
			g.toGuest.Close()
			g.fromHost.Close()
		}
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
		return fail(fmt.Errorf("cannot compile wasm module %s: %w", spec.Entry[0], err))
	}
	for _, name := range exports {
		if _, ok := compiled.ExportedFunctions()[name]; !ok {
			return fail(fmt.Errorf("wasm module %s missing export %s. Build with GOOS=wasip1 GOARCH=wasm "+
				"go build -buildmode=c-shared", spec.Entry[0], name))
		}
	}
	g.fromGuest, g.toHost = io.Pipe()
	g.fromHost, g.toGuest = io.Pipe()
	g.initializing = true
	initBudget := g.newBudget()
	initBudget.begin()
	g.module, err = g.runtime.InstantiateModule(g.ctx, compiled, wazero.NewModuleConfig().WithName(spec.Name).
		WithStartFunctions("_initialize").WithStdout(logs).WithStderr(logs).
		WithSysWalltime().WithSysNanotime().WithSysNanosleep().WithRandSource(rand.Reader))
	initBudget.pause()
	g.initializing = false
	g.mu.Lock()
	clear(g.held)
	g.mu.Unlock()
	if err != nil {
		if cause := context.Cause(g.ctx); cause != nil {
			err = cause
		}
		return fail(fmt.Errorf("wasm module %s failed to start: %w", spec.Entry[0], err))
	}
	go g.route()
	go g.loop()
	return g, nil
}

// guest manages a running WebAssembly module instance and its single-threaded execution loop.
type guest struct {
	runtime wazero.Runtime
	module  api.Module
	levels  []calls
	depth   int
	ctx     context.Context
	cancel  context.CancelCauseFunc
	// Maximum duration allowed for a single guest call before cancellation.
	callLimit time.Duration
	// Active call deadline tracker for the in-flight guest invocation.
	budget *budget
	// Tokens allocated by the currently executing frame so they are freed on return.
	frameHeld    *[]uint32
	writeMu      sync.Mutex
	mu           sync.Mutex
	queue        []*protocolv1.Frame
	ready        chan struct{}
	replies      map[int64]chan *protocolv1.Frame
	active       map[int64]bool
	gone         map[int64]bool
	held         map[uint32][]byte
	tokens       uint32
	done         chan struct{}
	err          error
	stopping     bool
	initializing bool
	// Bidirectional pipes for protocol frames between host and guest.
	fromGuest *io.PipeReader
	toHost    *io.PipeWriter
	fromHost  *io.PipeReader
	toGuest   *io.PipeWriter
}

// newBudget creates a call deadline tracker that cancels the guest when callLimit expires.
func (g *guest) newBudget() *budget {
	return &budget{limit: g.callLimit, expired: func() {
		g.cancel(fmt.Errorf("exceeded call limit of %s", g.callLimit))
	}}
}

// calls caches exported allocator/dispatch/free functions for a given reentrant call depth.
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

// route reads incoming frames from the host until the stream closes or the module stops.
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

// accept dispatches replies, cancels queued or active calls, and enqueues incoming requests.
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
		if g.active[id] {
			go g.send(wire.Reply(id, nil, errors.New("duplicate in-flight request id")))
			return
		}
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

// loop processes queued host requests sequentially on the module's owning goroutine.
func (g *guest) loop() {
	for g.ctx.Err() == nil {
		if frame, ok := g.pop(); ok {
			g.run(frame)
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

// run invokes the module with a single request frame and sends back its reply.
func (g *guest) run(frame *protocolv1.Frame) {
	prevBudget := g.budget
	currentBudget := g.newBudget()
	g.budget = currentBudget
	currentBudget.begin()
	defer func() {
		currentBudget.pause()
		g.budget = prevBudget
	}()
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
	// Always send a reply for requests with an ID so callers do not block indefinitely.
	answer := &protocolv1.Frame{}
	switch {
	case reply == nil:
		answer = wire.Reply(id, nil, errors.New("module returned no reply"))
	case proto.Unmarshal(reply, answer) != nil || answer.GetId() != id || answer.GetReply() == nil:
		answer = wire.Reply(id, nil, errors.New("module returned an invalid reply frame"))
	}
	if err := g.send(answer); errors.Is(err, wire.ErrTooLarge) {
		g.send(wire.Reply(id, nil, fmt.Errorf("reply too large: %w", err)))
	}
}

func (g *guest) send(frame *protocolv1.Frame) error {
	g.writeMu.Lock()
	defer g.writeMu.Unlock()
	return wire.Write(g.toHost, frame)
}

// invoke marshals a request into guest memory, calls icebath_call, and reads the reply.
func (g *guest) invoke(frame []byte) ([]byte, error) {
	var allocated []uint32
	prevHeld := g.frameHeld
	g.frameHeld = &allocated
	defer func() {
		g.frameHeld = prevHeld
		if len(allocated) > 0 {
			g.mu.Lock()
			for _, tok := range allocated {
				delete(g.held, tok)
			}
			g.mu.Unlock()
		}
	}()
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
		return nil, errors.New("module returned an out-of-bounds buffer pointer")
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
		return nil, errors.New("module returned an out-of-bounds reply slice")
	}
	reply := append([]byte(nil), view...)
	if _, err := f.free.Call(g.ctx, uint64(at)); err != nil {
		return nil, err
	}
	return reply, nil
}

// hostCall handles an outbound RPC from the module to the host, servicing reentrant host calls while waiting for the reply.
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
	if g.initializing {
		if id == 0 {
			return 0
		}
		return g.hold(wire.Reply(id, nil, errInitHostCall))
	}
	if id == 0 {
		g.send(frame)
		return 0
	}
	reply := make(chan *protocolv1.Frame, 1)
	g.mu.Lock()
	if g.replies[id] != nil {
		g.mu.Unlock()
		return g.hold(wire.Reply(id, nil, errors.New("duplicate in-flight request id")))
	}
	g.replies[id] = reply
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.replies, id)
		g.mu.Unlock()
	}()
	callerBudget := g.budget
	if callerBudget != nil {
		callerBudget.pause()
		defer callerBudget.resume()
	}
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
			g.run(queued)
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

// hold stores a marshaled reply until the module fetches it via hostRead, returning packed token and length.
func (g *guest) hold(reply *protocolv1.Frame) uint64 {
	data, err := proto.Marshal(reply)
	if err != nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for {
		g.tokens++
		if g.tokens == 0 {
			g.tokens++
		}
		if g.held[g.tokens] == nil {
			break
		}
	}
	tok := g.tokens
	g.held[tok] = data
	if g.frameHeld != nil {
		*g.frameHeld = append(*g.frameHeld, tok)
	}
	return uint64(tok)<<32 | uint64(uint32(len(data)))
}

// hostRead copies a stored reply into guest linear memory and deletes the token.
func (g *guest) hostRead(_ context.Context, mod api.Module, token, ptr uint32) {
	g.mu.Lock()
	data := g.held[token]
	delete(g.held, token)
	g.mu.Unlock()
	mod.Memory().Write(ptr, data)
}

// hostCancelled reports whether the given host request ID was canceled.
func (g *guest) hostCancelled(_ context.Context, _ api.Module, id uint64) uint32 {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.gone[int64(id)] {
		return 1
	}
	return 0
}

// budget enforces per-call execution time limits, excluding time spent waiting on host RPCs.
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

// start arms the timeout timer for the remaining budget, if a call limit is configured.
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
