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
