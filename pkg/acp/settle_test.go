package acp

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// slow delays notification handling to test Settle ordering.
type slow struct {
	mu   sync.Mutex
	took []string
}

func (s *slow) Request(context.Context, string, json.RawMessage) (any, error) { return struct{}{}, nil }

func (s *slow) Notification(_ context.Context, method string, _ json.RawMessage) {
	time.Sleep(20 * time.Millisecond)
	s.mu.Lock()
	s.took = append(s.took, method)
	s.mu.Unlock()
}

func (s *slow) seen() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.took, ",")
}

func TestWhatWasToldBeforeAnAnswerIsSettled(t *testing.T) {
	// Peer sends three notifications before replying, so Settle must wait for all three.
	toUs, fromThem := io.Pipe()
	toThem, fromUs := io.Pipe()
	handler := &slow{}
	conn := NewConn(toUs, fromUs, handler)
	go conn.Serve(context.Background())
	go func() {
		line := make([]byte, 4096)
		n, _ := toThem.Read(line)
		var asked struct {
			ID int64 `json:"id"`
		}
		json.Unmarshal(line[:n], &asked)
		for _, told := range []string{"one", "two", "three"} {
			io.WriteString(fromThem, `{"jsonrpc":"2.0","method":"`+told+`"}`+"\n")
		}
		io.WriteString(fromThem, `{"jsonrpc":"2.0","id":1,"result":{}}`+"\n")
	}()
	if err := conn.Call(context.Background(), "ask", struct{}{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := conn.Settle(context.Background()); err != nil || handler.seen() != "one,two,three" {
		t.Errorf("after Settle: got %q, err=%v; want %q", handler.seen(), err, "one,two,three")
	}
	// Settle returns immediately when idle and respects context cancellation.
	if err := conn.Settle(context.Background()); err != nil {
		t.Errorf("idle Settle returned %v", err)
	}
	io.WriteString(fromThem, `{"jsonrpc":"2.0","method":"four"}`+"\n"+`{"jsonrpc":"2.0","method":"five"}`+"\n")
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		conn.mu.Lock()
		arrived := conn.arrived
		conn.mu.Unlock()
		if arrived == 5 || time.Now().After(deadline) {
			break
		}
	}
	short, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	if err := conn.Settle(short); err == nil {
		t.Error("expected error when Settle context is canceled")
	}
	// Remaining notifications are flushed before Serve exits on EOF.
	fromThem.Close()
	select {
	case <-conn.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for Serve to exit")
	}
	if handler.seen() != "one,two,three,four,five" {
		t.Errorf("after EOF: got %q, want %q", handler.seen(), "one,two,three,four,five")
	}
	if err := conn.Settle(context.Background()); err != nil {
		t.Errorf("post-close Settle returned %v", err)
	}
}
