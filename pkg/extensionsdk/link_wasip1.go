//go:build wasip1

package extensionsdk

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

//go:wasmimport icebath host_call
func hostCall(frame unsafe.Pointer, size uint32) uint64

//go:wasmimport icebath host_read
func hostRead(token uint32, buffer unsafe.Pointer)

//go:wasmimport icebath cancelled
func hostCancelled(id uint64) uint32

type wasmLink struct {
	next atomic.Int64
}

// builtinLink returns the WASM host link, which a guest has from its first call without running Main.
func builtinLink() link {
	return &wasmLink{}
}

// Pinned guest buffers shared with the WASM host so GC does not collect them mid-call. The map is made on the first pin.
var (
	buffersMu sync.Mutex
	buffers   map[uint32][]byte
)

func pin(buf []byte) uint32 {
	ptr := uint32(uintptr(unsafe.Pointer(unsafe.SliceData(buf))))
	buffersMu.Lock()
	if buffers == nil {
		buffers = map[uint32][]byte{}
	}
	buffers[ptr] = buf
	buffersMu.Unlock()
	return ptr
}

//go:wasmexport icebath_alloc
func guestAlloc(size uint32) uint32 {
	return pin(make([]byte, max(size, 1)))
}

//go:wasmexport icebath_free
func guestFree(ptr uint32) {
	buffersMu.Lock()
	delete(buffers, ptr)
	buffersMu.Unlock()
}

//go:wasmexport icebath_call
func guestCall(ptr, size uint32) uint64 {
	buffersMu.Lock()
	data := buffers[ptr]
	delete(buffers, ptr)
	buffersMu.Unlock()
	if uint32(len(data)) < size {
		return 0
	}
	var request protocolv1.Frame
	if proto.Unmarshal(data[:size], &request) != nil {
		return 0
	}
	id := request.GetId()
	ctx, p := watched(id)
	if id != 0 {
		servedMu.Lock()
		if _, exists := served[id]; exists {
			servedMu.Unlock()
			p.finish()
			reply, err := proto.Marshal(wire.Reply(id, nil, errors.New("duplicate in-flight frame id")))
			if err != nil {
				return 0
			}
			return uint64(pin(reply))<<32 | uint64(len(reply))
		}
		if served == nil {
			served = map[int64]*polled{}
		}
		served[id] = p
		servedMu.Unlock()
	}
	result, err := self.serve(ctx, &request)
	p.finish()
	if id != 0 {
		servedMu.Lock()
		delete(served, id)
		servedMu.Unlock()
	}
	if id == 0 {
		return 0
	}
	reply, err := proto.Marshal(wire.Reply(id, result, err))
	if err == nil && len(reply) > wire.MaxFrame {
		err = wire.ErrTooLarge
	}
	if err != nil {
		if reply, err = proto.Marshal(wire.Reply(id, nil, fmt.Errorf("failed to send reply: %w", err))); err != nil {
			return 0
		}
	}
	return uint64(pin(reply))<<32 | uint64(len(reply))
}

func (l *wasmLink) call(ctx context.Context, request *protocolv1.Frame, result proto.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	request.Id = l.next.Add(1)
	// Associate outgoing host calls with the active incoming request so the host can avoid deadlocks.
	if request.Cause = wire.CauseOf(ctx); request.Cause == 0 {
		request.Cause = sole()
	}
	frame, err := proto.Marshal(request)
	if err != nil {
		return err
	}
	if len(frame) > wire.MaxFrame {
		return wire.ErrTooLarge
	}
	packed := hostCall(unsafe.Pointer(unsafe.SliceData(frame)), uint32(len(frame)))
	pollServed()
	token, size := uint32(packed>>32), uint32(packed)
	if size == 0 {
		return errors.New("host did not return a reply")
	}
	buf := make([]byte, size)
	hostRead(token, unsafe.Pointer(unsafe.SliceData(buf)))
	var reply protocolv1.Frame
	if err := proto.Unmarshal(buf, &reply); err != nil {
		return err
	}
	if reply.GetId() != request.Id || reply.GetReply() == nil {
		return errors.New("host returned an invalid reply frame")
	}
	return wire.Answer(reply.GetReply(), result)
}

func (l *wasmLink) notify(notice *protocolv1.Frame) {
	notice.Id = 0
	if frame, err := proto.Marshal(notice); err == nil && len(frame) <= wire.MaxFrame {
		hostCall(unsafe.Pointer(unsafe.SliceData(frame)), uint32(len(frame)))
		pollServed()
	}
}

// In-flight guest requests by frame id, guarded by servedMu. The map is made on the first request.
var (
	servedMu sync.Mutex
	served   map[int64]*polled
)

// pollServed checks host cancellation for all in-flight guest requests.
func pollServed() {
	servedMu.Lock()
	active := make([]*polled, 0, len(served))
	for _, p := range served {
		active = append(active, p)
	}
	servedMu.Unlock()
	for _, p := range active {
		p.poll()
	}
}

// sole returns the single active request ID, or 0 if zero or multiple requests are active.
func sole() int64 {
	servedMu.Lock()
	defer servedMu.Unlock()
	if len(served) != 1 {
		return 0
	}
	for id := range served {
		return id
	}
	return 0
}

func watched(id int64) (context.Context, *polled) {
	c := &polled{Context: context.Background(), id: uint64(id), done: make(chan struct{})}
	return wire.Serving(c, id), c
}

type polled struct {
	context.Context
	id        uint64
	mu        sync.Mutex
	done      chan struct{}
	err       error
	watchOnce sync.Once
}

func (c *polled) poll() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil && c.id != 0 && hostCancelled(c.id) != 0 {
		c.err = context.Canceled
		close(c.done)
	}
	return c.err
}

func (c *polled) finish() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil {
		c.err = context.Canceled
		close(c.done)
	}
}

func (c *polled) Done() <-chan struct{} {
	if c.poll() == nil && c.id != 0 {
		c.watchOnce.Do(func() {
			go func() {
				ticker := time.NewTicker(10 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-c.done:
						return
					case <-ticker.C:
						if c.poll() != nil {
							return
						}
					}
				}
			}()
		})
	}
	return c.done
}

func (c *polled) Err() error { return c.poll() }

// Main is a no-op in WASM builds, where icebath invokes exported functions directly.
// Build WASM modules with GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared.
func Main() {}
