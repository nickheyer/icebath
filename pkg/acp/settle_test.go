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

// A handler that takes its time over each notification and keeps them in the order they were handed over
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
	// The other end tells three things and then answers: the answer is read at once, and settling waits for the three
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
		t.Errorf("after settling %q was handed over, %v", handler.seen(), err)
	}
	// With nothing told there is nothing to wait for, and a context that is done ends the wait
	if err := conn.Settle(context.Background()); err != nil {
		t.Errorf("settling with nothing told gave %v", err)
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
		t.Error("a wait given up went on to its end")
	}
	// What the other end told last is still handed over once its stream ends
	fromThem.Close()
	select {
	case <-conn.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the connection never ended")
	}
	if handler.seen() != "one,two,three,four,five" {
		t.Errorf("by the end of the stream %q was handed over", handler.seen())
	}
	if err := conn.Settle(context.Background()); err != nil {
		t.Errorf("settling a connection that ended gave %v", err)
	}
}
