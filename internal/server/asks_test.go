package server

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
)

type testAsk struct {
	id    string
	ended bool
	text  string
}

func TestAsksLifecycle(t *testing.T) {
	var a Asks[testAsk, string]

	// Ask with no open stream returns ErrNoWindow.
	if _, err := a.Ask(t.Context(), "win-a", func(id string) testAsk { return testAsk{id: id} }, func(id string) testAsk { return testAsk{id: id, ended: true} }); !errors.Is(err, ErrNoWindow) {
		t.Fatalf("Ask without stream = %v, want ErrNoWindow", err)
	}

	// Open stream, ask, reject answer from another window, accept answer from same window.
	asks, gone, done := a.Open("win-a")
	defer done()
	if !a.Listening("win-a") {
		t.Fatal("Listening(win-a) = false after Open")
	}

	type askResult struct {
		ans string
		err error
	}
	res := make(chan askResult, 1)
	go func() {
		ans, err := a.Ask(t.Context(), "win-a",
			func(id string) testAsk { return testAsk{id: id, text: "ping"} },
			func(id string) testAsk { return testAsk{id: id, ended: true} },
		)
		res <- askResult{ans: ans, err: err}
	}()

	gotAsk := <-asks
	if gotAsk.id == "" || gotAsk.text != "ping" || gotAsk.ended {
		t.Fatalf("received ask = %+v", gotAsk)
	}
	if !a.Answer("win-other", gotAsk.id, "wrong") {
		t.Fatal("Answer from another window returned gone=false, want true")
	}
	select {
	case r := <-res:
		t.Fatalf("Ask resolved from wrong window's answer: %+v", r)
	default:
	}
	if a.Answer("win-a", gotAsk.id, "pong") {
		t.Fatal("Answer from matching window returned gone=true, want false")
	}
	got := <-res
	if got.err != nil || got.ans != "pong" {
		t.Fatalf("Ask result = (%q, %v), want (\"pong\", nil)", got.ans, got.err)
	}

	// Canceling ctx returns the context error and sends an ended ask on the stream.
	askCtx, cancelAsk := context.WithCancel(t.Context())
	res = make(chan askResult, 1)
	go func() {
		ans, err := a.Ask(askCtx, "win-a",
			func(id string) testAsk { return testAsk{id: id, text: "slow"} },
			func(id string) testAsk { return testAsk{id: id, ended: true} },
		)
		res <- askResult{ans: ans, err: err}
	}()
	slowAsk := <-asks
	cancelAsk()
	got = <-res
	if !errors.Is(got.err, context.Canceled) {
		t.Fatalf("canceled Ask err = %v, want context.Canceled", got.err)
	}
	endAsk := <-asks
	if !endAsk.ended || endAsk.id != slowAsk.id {
		t.Fatalf("ended ask = %+v, want ended=true id=%q", endAsk, slowAsk.id)
	}

	// Second Open of the same window closes the first stream's gone channel.
	asks2, gone2, done2 := a.Open("win-a")
	select {
	case <-gone:
	default:
		t.Fatal("first stream gone channel not closed after second Open")
	}
	select {
	case <-gone2:
		t.Fatal("second stream gone channel closed prematurely")
	default:
	}
	// Closing the replaced stream must not close the replacement.
	done()
	if !a.Listening("win-a") {
		t.Fatal("closing replaced stream removed active stream")
	}

	// Closing the active stream while an Ask waits returns ErrNoWindow.
	res = make(chan askResult, 1)
	go func() {
		ans, err := a.Ask(t.Context(), "win-a",
			func(id string) testAsk { return testAsk{id: id, text: "drop"} },
			func(id string) testAsk { return testAsk{id: id, ended: true} },
		)
		res <- askResult{ans: ans, err: err}
	}()
	<-asks2
	done2()
	got = <-res
	if !errors.Is(got.err, ErrNoWindow) {
		t.Fatalf("Ask after stream close err = %v, want ErrNoWindow", got.err)
	}
}

type fakeAskStream struct {
	ch chan testAsk
}

func (f *fakeAskStream) Receive() (testAsk, error) {
	ask, ok := <-f.ch
	if !ok {
		return testAsk{}, io.EOF
	}
	return ask, nil
}

func (f *fakeAskStream) Close() error { return nil }

func TestAnsweringCancelsOnEndedReadyOnceAndStopsOnUnimplemented(t *testing.T) {
	// An ended ask cancels the running answer's context, and ready is called once.
	stream := &fakeAskStream{ch: make(chan testAsk, 4)}
	ctx, cancel := context.WithCancel(t.Context())
	var readyCount atomic.Int32
	readyCh := make(chan struct{})
	started := make(chan struct{})
	canceled := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)
		Answering(ctx,
			func(context.Context) (*fakeAskStream, error) { return stream, nil },
			func(q testAsk) (string, bool) { return q.id, q.ended },
			func(askCtx context.Context, q testAsk) {
				close(started)
				<-askCtx.Done()
				close(canceled)
			},
			func() {
				if readyCount.Add(1) == 1 {
					close(readyCh)
				}
			},
		)
	}()

	<-readyCh
	stream.ch <- testAsk{id: "a1", text: "work"}
	<-started
	stream.ch <- testAsk{id: "a1", ended: true}
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("ended ask did not cancel running answer context")
	}
	cancel()
	close(stream.ch)
	<-done
	if n := readyCount.Load(); n != 1 {
		t.Fatalf("ready called %d times, want 1", n)
	}

	// First open failure still calls ready once.
	failCtx, cancelFail := context.WithCancel(t.Context())
	var failReady atomic.Int32
	failDone := make(chan struct{})
	go func() {
		defer close(failDone)
		Answering(failCtx,
			func(context.Context) (*fakeAskStream, error) {
				cancelFail()
				return nil, connect.NewError(connect.CodeUnavailable, "down")
			},
			func(q testAsk) (string, bool) { return q.id, q.ended },
			func(context.Context, testAsk) {},
			func() { failReady.Add(1) },
		)
	}()
	<-failDone
	if n := failReady.Load(); n != 1 {
		t.Fatalf("ready count after failed open = %d, want 1", n)
	}

	// Already canceled context still calls ready once without calling open.
	doneCtx, cancelDone := context.WithCancel(t.Context())
	cancelDone()
	var canceledReady, canceledOpens atomic.Int32
	Answering(doneCtx,
		func(context.Context) (*fakeAskStream, error) {
			canceledOpens.Add(1)
			return nil, nil
		},
		func(q testAsk) (string, bool) { return q.id, q.ended },
		func(context.Context, testAsk) {},
		func() { canceledReady.Add(1) },
	)
	if canceledReady.Load() != 1 || canceledOpens.Load() != 0 {
		t.Fatalf("canceled ctx: ready=%d opens=%d, want 1 and 0", canceledReady.Load(), canceledOpens.Load())
	}

	// CodeUnimplemented ends Answering immediately without retrying.
	var unimplOpens, unimplReady atomic.Int32
	unimplDone := make(chan struct{})
	go func() {
		defer close(unimplDone)
		Answering(t.Context(),
			func(context.Context) (*fakeAskStream, error) {
				unimplOpens.Add(1)
				return nil, connect.NewError(connect.CodeUnimplemented, "not supported")
			},
			func(q testAsk) (string, bool) { return q.id, q.ended },
			func(context.Context, testAsk) {},
			func() { unimplReady.Add(1) },
		)
	}()
	select {
	case <-unimplDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Answering did not exit promptly on CodeUnimplemented")
	}
	if unimplOpens.Load() != 1 || unimplReady.Load() != 1 {
		t.Fatalf("CodeUnimplemented: opens=%d ready=%d, want 1 and 1", unimplOpens.Load(), unimplReady.Load())
	}
}
