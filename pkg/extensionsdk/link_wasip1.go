//go:build wasip1

package extensionsdk

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

//go:wasmimport icebath host_call
func hostCall(frame unsafe.Pointer, size uint32) uint64

//go:wasmimport icebath host_read
func hostRead(token uint32, buffer unsafe.Pointer)

//go:wasmimport icebath cancelled
func hostCancelled(id uint64) uint32

// Frames as calls between the module and icebath: icebath calls icebath_call with each of its requests, the module calls host_call with
// each of its own and reads the reply with host_read
type wasmLink struct {
	next atomic.Int64
}

func init() {
	self.link = &wasmLink{}
}

// Buffers icebath writes into or reads from, held so the collector keeps them
var (
	buffersMu sync.Mutex
	buffers   = map[uint32][]byte{}
)

func pin(buf []byte) uint32 {
	ptr := uint32(uintptr(unsafe.Pointer(unsafe.SliceData(buf))))
	buffersMu.Lock()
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

// Serves one frame of icebath, answering the reply packed as its address and length, zero for a notice
//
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
	ctx, done := watched(id)
	if id != 0 {
		servedMu.Lock()
		served[id] = true
		servedMu.Unlock()
	}
	result, err := self.serve(ctx, &request)
	done()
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
		if reply, err = proto.Marshal(wire.Reply(id, nil, fmt.Errorf("the answer could not be sent: %w", err))); err != nil {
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
	// A request asked as the module serves one of icebath names that one, which icebath may be waiting on. Asked with no context of one,
	// it names the one request of icebath served now while there is one alone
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
	token, size := uint32(packed>>32), uint32(packed)
	if size == 0 {
		return errors.New("icebath did not reply")
	}
	buf := make([]byte, size)
	hostRead(token, unsafe.Pointer(unsafe.SliceData(buf)))
	var reply protocolv1.Frame
	if err := proto.Unmarshal(buf, &reply); err != nil {
		return err
	}
	if reply.GetId() != request.Id || reply.GetReply() == nil {
		return errors.New("icebath answered with a frame that is not a reply to the request")
	}
	return wire.Answer(reply.GetReply(), result)
}

func (l *wasmLink) notify(notice *protocolv1.Frame) {
	notice.Id = 0
	if frame, err := proto.Marshal(notice); err == nil && len(frame) <= wire.MaxFrame {
		hostCall(unsafe.Pointer(unsafe.SliceData(frame)), uint32(len(frame)))
	}
}

// Requests of icebath the module serves now, by id
var (
	servedMu sync.Mutex
	served   = map[int64]bool{}
)

// Id of the one request of icebath the module serves now, which a request asked with no context of one is taken to be asked as part of; 0
// while none or several are served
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

// Context of one request of icebath, ended once icebath says its caller went away, which a request the module asks under it names as its
// cause
func watched(id int64) (context.Context, func()) {
	c := &polled{Context: context.Background(), id: uint64(id), done: make(chan struct{})}
	return wire.Serving(c, id), c.finish
}

type polled struct {
	context.Context
	id   uint64
	mu   sync.Mutex
	done chan struct{}
	err  error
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
	c.poll()
	return c.done
}

func (c *polled) Err() error { return c.poll() }

// Does nothing in a module, where icebath calls the exported functions, so one main serves both builds. Build the module with
// GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared
func Main() {}
