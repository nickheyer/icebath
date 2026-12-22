package server

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
)

// ReceiptsKept is how many answers one Receipts remembers, the oldest forgotten first.
const ReceiptsKept = 1024

// RequestIDMost is the longest request ID a client may send, in bytes.
const RequestIDMost = 256

// Receipts remembers what a service answered the requests that carried a client-made request ID, so a request sent again with the same
// ID, after its client lost the connection before the answer arrived, gets the first answer instead of doing the work a second time.
// The zero value is ready to use and is safe for concurrent use.
type Receipts[T proto.Message] struct {
	mu    sync.Mutex
	taken map[string]*receipt[T]
	// Keys of taken in the order their first request arrived, the oldest first
	order []string
}

// receipt is what the first request under one request ID came to. done closes when that request ends.
type receipt[T proto.Message] struct {
	done   chan struct{}
	answer T
	failed bool
}

// Once runs do for the request ID id within scope and returns its answer. scope names whose request it is and what it acts on (the
// profile, and the board, room or session the request names), so the same ID in another scope is another request. A request whose ID an
// earlier request of the same scope carried gets that request's answer, a copy of it, without do running again, and waits for it while
// it still runs. A request whose do failed leaves no receipt, so the same ID runs do again. An empty id runs do every time, and an id
// longer than RequestIDMost is refused.
func (r *Receipts[T]) Once(ctx context.Context, scope, id string, do func() (T, error)) (T, error) {
	var zero T
	if id == "" {
		return do()
	}
	if len(id) > RequestIDMost {
		return zero, connect.NewError(connect.CodeInvalidArgument, "A request ID is at most "+strconv.Itoa(RequestIDMost)+
			" bytes long. Send a shorter one.")
	}
	key := scope + "\x00" + id
	for {
		held, first := r.hold(key)
		if first {
			return r.first(key, held, do)
		}
		select {
		case <-held.done:
		case <-ctx.Done():
			return zero, stopped(ctx)
		}
		if !held.failed {
			return proto.CloneOf(held.answer), nil
		}
		// The first request failed and left nothing behind, so this one does the work.
	}
}

// hold returns the receipt kept under key, or makes one and reports that the caller's request is the first under key.
func (r *Receipts[T]) hold(key string) (*receipt[T], bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if held := r.taken[key]; held != nil {
		return held, false
	}
	if r.taken == nil {
		r.taken = map[string]*receipt[T]{}
	}
	held := &receipt[T]{done: make(chan struct{})}
	r.taken[key] = held
	r.order = append(r.order, key)
	if over := len(r.order) - ReceiptsKept; over > 0 {
		for _, old := range r.order[:over] {
			delete(r.taken, old)
		}
		r.order = slices.Delete(r.order, 0, over)
	}
	return held, true
}

// first runs do as the first request under key and settles held for every request waiting on it: with a copy of the answer, or as
// failed, with its receipt dropped, when do failed or never returned.
func (r *Receipts[T]) first(key string, held *receipt[T], do func() (T, error)) (answer T, err error) {
	finished := false
	defer func() {
		r.mu.Lock()
		if finished && err == nil {
			held.answer = proto.CloneOf(answer)
		} else {
			held.failed = true
			if r.taken[key] == held {
				delete(r.taken, key)
				if at := slices.Index(r.order, key); at >= 0 {
					r.order = slices.Delete(r.order, at, at+1)
				}
			}
		}
		r.mu.Unlock()
		close(held.done)
	}()
	answer, err = do()
	finished = true
	return answer, err
}

// stopped is the error of a repeated request whose caller stopped waiting for the first request with its ID.
func stopped(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return connect.NewError(connect.CodeDeadlineExceeded,
			"The request ran out of time while the same request sent earlier was still running. Send it again with the same request ID.")
	}
	return connect.NewError(connect.CodeCanceled,
		"The request was cancelled while the same request sent earlier was still running. Send it again with the same request ID.")
}
