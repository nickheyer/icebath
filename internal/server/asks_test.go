package server

import (
	"context"
	"errors"
	"testing"
)

type testAsk struct {
	id    string
	ended bool
	text  string
}

func TestAsksLifecycle(t *testing.T) {
	var a Asks[testAsk, string]

	// Ask with no open stream returns ErrNoClient.
	if _, err := a.Ask(t.Context(), "win-a", func(id string) testAsk { return testAsk{id: id} },
		func(id string) testAsk { return testAsk{id: id, ended: true} }); !errors.Is(err, ErrNoClient) {
		t.Fatalf("Ask without stream = %v, want ErrNoClient", err)
	}

	// Await names no window: it refuses at once.
	if err := a.Await(t.Context(), ""); !errors.Is(err, ErrNoClient) {
		t.Fatalf("Await(\"\") = %v, want ErrNoClient", err)
	}
	if a.Listening("") {
		t.Fatal("Listening(\"\") = true, want false")
	}

	// Open stream, ask, reject answer from another window, accept answer from same window.
	asks, gone, done := a.Open("win-a")
	defer done()
	if !a.Listening("win-a") {
		t.Fatal("Listening(win-a) = false after Open")
	}
	if err := a.Await(t.Context(), "win-a"); err != nil {
		t.Fatalf("Await(win-a) after Open = %v, want nil", err)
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
	if !a.Answer("win-a", gotAsk.id, "again") {
		t.Fatal("second Answer to an answered ask returned gone=false, want true")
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

	// Closing the active stream while an Ask waits returns ErrNoClient.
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
	if !errors.Is(got.err, ErrNoClient) {
		t.Fatalf("Ask after stream close err = %v, want ErrNoClient", got.err)
	}
	if a.Listening("win-a") {
		t.Fatal("Listening(win-a) = true after the active stream closed")
	}
}

func TestAwaitWakesWhenTheStreamOpens(t *testing.T) {
	var a Asks[testAsk, string]

	// A cancelled wait returns the context error.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := a.Await(canceled, "win-a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Await(canceled) = %v, want context.Canceled", err)
	}

	// A wait for one window keeps waiting while another window opens, and returns once its own stream opens.
	waited := make(chan error, 1)
	go func() { waited <- a.Await(t.Context(), "win-a") }()
	_, _, doneOther := a.Open("win-b")
	defer doneOther()
	select {
	case err := <-waited:
		t.Fatalf("Await(win-a) returned %v when only win-b opened", err)
	default:
	}
	_, _, done := a.Open("win-a")
	defer done()
	if err := <-waited; err != nil {
		t.Fatalf("Await(win-a) after Open = %v, want nil", err)
	}
}
