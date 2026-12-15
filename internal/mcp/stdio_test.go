package mcp

import (
	"errors"
	"io"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type unreadStdin struct {
	writing chan struct{}
	closed  chan struct{}
	once    sync.Once
}

func (w *unreadStdin) Write([]byte) (int, error) {
	close(w.writing)
	<-w.closed
	return 0, io.ErrClosedPipe
}

func (w *unreadStdin) Close() error {
	w.once.Do(func() { close(w.closed) })
	return nil
}

func TestStdioCloseInterruptsBlockedSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stdin := &unreadStdin{writing: make(chan struct{}), closed: make(chan struct{})}
		stdout, output := io.Pipe()
		defer output.Close()
		transport := StartStream(StreamParams{Stdin: stdin, Stdout: stdout, Done: stdin.closed})
		msg, err := NewNotification("ping", nil)
		if err != nil {
			t.Fatal(err)
		}
		sent := make(chan error, 1)
		go func() { sent <- transport.Send(t.Context(), msg) }()
		<-stdin.writing
		closed := make(chan error, 1)
		go func() { closed <- transport.Close() }()
		select {
		case err := <-closed:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			stdin.Close()
			t.Fatal("Close waited on a blocked sender")
		}
		if err := <-sent; !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("Send returned %v, want a closed pipe", err)
		}
		if err := transport.Send(t.Context(), msg); err == nil {
			t.Fatal("Send wrote after Close")
		}
	})
}
