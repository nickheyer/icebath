package speech

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// ownRecognizer simulates a fed recognizer for tests, recording received audio chunks in order.
type ownRecognizer struct {
	mu    sync.Mutex
	heard []byte
	feeds int
	// Returns a Hearing response based on accumulated audio and stream-end state.
	answer func(heard []byte, end bool) (Hearing, error)
}

func (o *ownRecognizer) feed(_ context.Context, pcm []byte, end bool) (Hearing, error) {
	o.mu.Lock()
	o.heard = append(o.heard, pcm...)
	o.feeds++
	heard := append([]byte(nil), o.heard...)
	o.mu.Unlock()
	return o.answer(heard, end)
}

func TestFedHearsPartialAndFinalWords(t *testing.T) {
	own := &ownRecognizer{answer: func(heard []byte, end bool) (Hearing, error) {
		switch {
		case end:
			return Hearing{Done: true}, nil
		case len(heard) == 1:
			return Hearing{Words: []Words{{Text: "hello"}}}, nil
		case len(heard) == 2:
			return Hearing{Words: []Words{{Text: "hello wor"}}}, nil
		}
		return Hearing{Words: []Words{{Text: "hello world.", Final: true}, {Text: "and"}}, Ended: true}, nil
	}}
	partials := make(chan string, 16)
	fed := Feeding(context.Background(), "listener", func(text string) { partials <- text }, own.feed, nil)
	var live Live = fed
	endpointed, ok := live.(Endpointed)
	if !ok {
		t.Fatal("Fed session does not implement Endpointed")
	}
	for i, want := range []string{"hello", "hello wor", "hello world. and"} {
		fed.Push([]byte{byte('a' + i)})
		select {
		case got := <-partials:
			if got != want {
				t.Fatalf("partial %q after piece %d, want %q", got, i, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("no partial text after piece %d", i)
		}
	}
	select {
	case <-endpointed.Ended():
	case <-time.After(2 * time.Second):
		t.Fatal("Ended channel did not close after endpoint detection")
	}
	final := fed.Finish(2)
	if !final.Success || final.Text != "hello world. and" || final.Provider != "listener" || final.NoSpeech {
		t.Fatalf("final = %+v", final)
	}
	if how, _ := fed.How(); how != ListenHeard {
		t.Fatalf("How() = %s, want %s", how, ListenHeard)
	}
	own.mu.Lock()
	defer own.mu.Unlock()
	if !bytes.Equal(own.heard, []byte("abc")) {
		t.Fatalf("fed audio = %q, want %q", own.heard, "abc")
	}
	fed.Push([]byte("late"))
	if !bytes.Equal(own.heard, []byte("abc")) {
		t.Fatal("audio pushed after Finish was fed to recognizer")
	}
}

func TestFedHearsSilence(t *testing.T) {
	own := &ownRecognizer{answer: func(_ []byte, end bool) (Hearing, error) {
		if end {
			return Hearing{Done: true, NoSpeech: true}, nil
		}
		return Hearing{}, nil
	}}
	fed := Feeding(context.Background(), "listener", nil, own.feed, nil)
	fed.Push(make([]byte, 3200))
	final := fed.Finish(2)
	if !final.Success || !final.NoSpeech || final.Text != "" {
		t.Fatalf("silence result = %+v", final)
	}
}

func TestFedCancelLetsGo(t *testing.T) {
	held := make(chan struct{})
	var abandoned sync.WaitGroup
	abandoned.Add(1)
	partials := make(chan string, 4)
	fed := Feeding(context.Background(), "listener", func(text string) { partials <- text }, func(ctx context.Context, _ []byte, _ bool) (Hearing, error) {
		close(held)
		<-ctx.Done()
		// Responses arriving after cancellation should be ignored.
		return Hearing{Words: []Words{{Text: "too late", Final: true}}}, nil
	}, abandoned.Done)
	fed.Push([]byte{1})
	<-held
	fed.Cancel()
	abandoned.Wait()
	final := fed.Finish(1)
	if final.Success || final.Error != "cancelled" {
		t.Fatalf("cancelled result = %+v", final)
	}
	if how, _ := fed.How(); how != ListenCancelled {
		t.Fatalf("How() = %s, want %s", how, ListenCancelled)
	}
	select {
	case text := <-partials:
		t.Fatalf("unexpected partial after cancel: %q", text)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestFedFailsAndTimesOut(t *testing.T) {
	broke := errors.New("listener extension stopped mid-stream")
	fails := Feeding(context.Background(), "listener", nil, func(context.Context, []byte, bool) (Hearing, error) { return Hearing{}, broke }, nil)
	fails.Push([]byte{1})
	if final := fails.Finish(2); final.Success || final.Error != broke.Error() {
		t.Fatalf("failed recognizer result = %+v", final)
	}
	if how, _ := fails.How(); how != ListenFailed {
		t.Fatalf("How() = %s, want %s", how, ListenFailed)
	}
	abandoned := make(chan struct{})
	slow := Feeding(context.Background(), "listener", nil, func(context.Context, []byte, bool) (Hearing, error) { return Hearing{}, nil },
		func() { close(abandoned) })
	if final := slow.Finish(0.2); final.Success || final.Error != "live transcription timed out" {
		t.Fatalf("timed-out recognizer result = %+v", final)
	}
	if how, _ := slow.How(); how != ListenTimeout {
		t.Fatalf("How() = %s, want %s", how, ListenTimeout)
	}
	select {
	case <-abandoned:
	case <-time.After(time.Second):
		t.Fatal("abandon callback was not invoked on timeout")
	}
}
