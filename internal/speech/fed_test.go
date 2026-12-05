package speech

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// A recognizer of the test's own that hears in feeds, as one of an extension does: the audio it was fed in order, and what it answers each
// feed with by how much audio it heard
type ownRecognizer struct {
	mu    sync.Mutex
	heard []byte
	feeds int
	// Answer of a feed by the audio heard so far and whether the audio ended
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
		t.Fatal("a fed transcription does not say where the speaker stopped")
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
		t.Fatal("the recognizer heard the speaker stop and nothing says so")
	}
	final := fed.Finish(2)
	if !final.Success || final.Text != "hello world. and" || final.Provider != "listener" || final.NoSpeech {
		t.Fatalf("final %+v", final)
	}
	if how, _ := fed.How(); how != ListenHeard {
		t.Fatalf("ended as %s", how)
	}
	own.mu.Lock()
	defer own.mu.Unlock()
	if !bytes.Equal(own.heard, []byte("abc")) {
		t.Fatalf("the recognizer was fed %q, want the pieces in their order", own.heard)
	}
	fed.Push([]byte("late"))
	if !bytes.Equal(own.heard, []byte("abc")) {
		t.Fatal("audio after the end was fed")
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
		t.Fatalf("silence came back as %+v", final)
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
		// An answer that comes after the user stopped is heard by nobody
		return Hearing{Words: []Words{{Text: "too late", Final: true}}}, nil
	}, abandoned.Done)
	fed.Push([]byte{1})
	<-held
	fed.Cancel()
	abandoned.Wait()
	final := fed.Finish(1)
	if final.Success || final.Error != "cancelled" {
		t.Fatalf("a cancelled transcription finished as %+v", final)
	}
	if how, _ := fed.How(); how != ListenCancelled {
		t.Fatalf("ended as %s", how)
	}
	select {
	case text := <-partials:
		t.Fatalf("words after the cancel reached the user: %q", text)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestFedFailsAndTimesOut(t *testing.T) {
	broke := errors.New("The extension listener stopped while its recognizer Listener listened, so the recording is transcribed whole.")
	fails := Feeding(context.Background(), "listener", nil, func(context.Context, []byte, bool) (Hearing, error) { return Hearing{}, broke }, nil)
	fails.Push([]byte{1})
	if final := fails.Finish(2); final.Success || final.Error != broke.Error() {
		t.Fatalf("a failed recognizer finished as %+v", final)
	}
	if how, _ := fails.How(); how != ListenFailed {
		t.Fatalf("ended as %s", how)
	}
	abandoned := make(chan struct{})
	slow := Feeding(context.Background(), "listener", nil, func(context.Context, []byte, bool) (Hearing, error) { return Hearing{}, nil },
		func() { close(abandoned) })
	if final := slow.Finish(0.2); final.Success || final.Error != "live transcription timed out" {
		t.Fatalf("a recognizer that never finished came back as %+v", final)
	}
	if how, _ := slow.How(); how != ListenTimeout {
		t.Fatalf("ended as %s", how)
	}
	select {
	case <-abandoned:
	case <-time.After(time.Second):
		t.Fatal("the recognizer was not told the transcription was given up")
	}
}
