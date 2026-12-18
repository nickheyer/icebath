package speech

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type delayedReadyWire struct {
	ready        atomic.Bool
	sess         atomic.Pointer[Session]
	sawEnded     chan struct{}
	sawEndedOnce sync.Once
}

func (w *delayedReadyWire) Open(*Socket) error { return nil }

func (w *delayedReadyWire) Ready() bool {
	if w.ready.Load() {
		return true
	}
	if s := w.sess.Load(); s != nil && s.inputEnded() && len(s.audio) == 0 {
		w.sawEndedOnce.Do(func() { close(w.sawEnded) })
	}
	return false
}

func (w *delayedReadyWire) Send(s *Socket, chunk []byte) error {
	return s.Binary(chunk)
}

func (w *delayedReadyWire) End(s *Socket) (*Transcript, error) {
	return nil, s.JSON(map[string]any{"type": "done"})
}

func (w *delayedReadyWire) Event(session *Session, event map[string]any) (*Transcript, error) {
	switch Field(event, "type") {
	case "ready":
		w.ready.Store(true)
	case "final":
		return session.Heard(Field(event, "text")), nil
	}
	return nil, nil
}

// TestLiveSessionPreservesBacklogWhenAudioEndsBeforeReady verifies that audio queued before ready
// is flushed and finalized once ready arrives, even when Finish was already called.
func TestLiveSessionPreservesBacklogWhenAudioEndsBeforeReady(t *testing.T) {
	wire := &delayedReadyWire{sawEnded: make(chan struct{})}
	var receivedBytes atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		// Send ready only after the client loop has drained audio and observed inputEnded() == true.
		select {
		case <-wire.sawEnded:
		case <-time.After(5 * time.Second):
			return
		}
		_ = conn.WriteJSON(map[string]any{"type": "ready"})
		for {
			kind, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if kind == websocket.BinaryMessage {
				receivedBytes.Add(int64(len(data)))
				continue
			}
			if strings.Contains(string(data), `"done"`) {
				_ = conn.WriteJSON(map[string]any{"type": "final", "text": "short phrase"})
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws://" + strings.TrimPrefix(srv.URL, "http://")
	sess := Socketed(context.Background(), nil, "sample", wsURL, nil, LiveRate, wire, nil)
	wire.sess.Store(sess)

	sess.Push(make([]byte, 640))
	sess.Push(make([]byte, 640))
	got := sess.Finish(5.0)
	if !got.Success || got.Text != "short phrase" {
		t.Fatalf("Finish() = %+v, want success 'short phrase'", got)
	}
	if receivedBytes.Load() != 1280 {
		t.Fatalf("server received %d PCM bytes, want 1280", receivedBytes.Load())
	}
}

// TestLiveSessionTimesOutWhenProviderNeverBecomesReady verifies that the session ends at FinishTimeout
// with "provider never became ready" when the server never emits a ready event.
func TestLiveSessionTimesOutWhenProviderNeverBecomesReady(t *testing.T) {
	prev := finishTimeout
	finishTimeout = 100 * time.Millisecond
	t.Cleanup(func() { finishTimeout = prev })

	wire := &delayedReadyWire{sawEnded: make(chan struct{})}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws://" + strings.TrimPrefix(srv.URL, "http://")
	sess := Socketed(context.Background(), nil, "sample", wsURL, nil, LiveRate, wire, nil)
	wire.sess.Store(sess)

	sess.Push(make([]byte, 640))
	start := time.Now()
	got := sess.Finish(5.0)
	if got.Success || got.Error != "provider never became ready" {
		t.Fatalf("Finish() = %+v, want failure 'provider never became ready'", got)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Finish() took %v, want finishTimeout (~100ms)", elapsed)
	}
}

// TranscriptOf strips the language tag and asr_text wrapper some recognizers emit, and keeps plain text as it is.
func TestTranscriptsLoseTheirLanguageWrapper(t *testing.T) {
	for reply, want := range map[string]string{"language English<asr_text>Hello there": "Hello there", " plain words ": "plain words"} {
		if got, err := TranscriptOf(reply); err != nil || got != want {
			t.Errorf("TranscriptOf(%q) = %q, %v, want %q", reply, got, err, want)
		}
	}
}

// Empty transcripts and repeated filler heard on silence are hallucinations, and real speech is not.
func TestSilenceHallucinationsAreRecognized(t *testing.T) {
	for transcript, want := range map[string]bool{"": true, "Thank you. Thank you. Thank you.": true, "Book a table for two": false} {
		if got := Hallucinated(transcript); got != want {
			t.Errorf("Hallucinated(%q) = %v, want %v", transcript, got, want)
		}
	}
}

// A language hint becomes the code local engines take: a region dropped, a script name read as its language, three-letter codes kept
// only when known, and nothing for a hint the engine does not list.
func TestLanguageHintsBecomeEngineCodes(t *testing.T) {
	for _, c := range []struct {
		hint      string
		supported []string
		want      string
	}{
		{"en-US", nil, "en"},
		{"繁體中文", nil, "zh"},
		{"HAW", []string{"haw"}, "haw"},
		{"english", nil, ""},
		{"fr", []string{"en"}, ""},
	} {
		if got := LanguageCode(c.hint, c.supported); got != c.want {
			t.Errorf("LanguageCode(%q, %q) = %q, want %q", c.hint, c.supported, got, c.want)
		}
	}
}
