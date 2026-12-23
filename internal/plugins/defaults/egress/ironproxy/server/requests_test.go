package server

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	egressv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/egress/v1"
)

// TestStopAndRestartAnswerARepeatOnce verifies that a Stop or Restart request sent again with the same request ID gets the first answer
// without touching the proxy again, here the process file a proxy that is gone left behind, and that another request ID and none act
// again.
func TestStopAndRestartAnswerARepeatOnce(t *testing.T) {
	s, cfg := keyProxy(t)
	ctx := t.Context()
	dir := s.egress.Dir(cfg)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, "iron-proxy.pid")
	// left writes the process file of a proxy that is gone, with a process ID no process can have on any system icebath runs on.
	left := func() {
		t.Helper()
		if err := os.WriteFile(stale, []byte("2147483646"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// forgotten reports whether a request took the process file away.
	forgotten := func() bool {
		_, err := os.Stat(stale)
		return os.IsNotExist(err)
	}
	for _, c := range []struct {
		what string
		send func(id string) (proto.Message, error)
	}{
		{"Stop", func(id string) (proto.Message, error) { return s.Stop(ctx, &egressv1.StopRequest{RequestId: id}) }},
		{"Restart", func(id string) (proto.Message, error) { return s.Restart(ctx, &egressv1.RestartRequest{RequestId: id}) }},
	} {
		left()
		first, err := c.send("request-a")
		if err != nil || !forgotten() {
			t.Fatalf("%s: the first request = %v, %v, want the stale process file removed", c.what, first, err)
		}
		left()
		again, err := c.send("request-a")
		if err != nil || !proto.Equal(first, again) {
			t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", c.what, again, err, first)
		}
		if forgotten() {
			t.Errorf("%s: the request sent again with its request ID touched the proxy again", c.what)
		}
		for _, id := range []string{"request-b", ""} {
			left()
			if _, err := c.send(id); err != nil || !forgotten() {
				t.Errorf("%s: the request with request ID %q = %v, want it run again and the stale process file removed", c.what, id, err)
			}
		}
	}
}

// TestStartingWaitsForAStopOfTheSameProxy verifies that a start of a profile's proxy waits while a stop of it still runs, and that a
// waiting start whose caller gives up is refused without starting anything.
func TestStartingWaitsForAStopOfTheSameProxy(t *testing.T) {
	s, cfg := keyProxy(t)
	release, err := s.hold(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	gaveUp, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.start(gaveUp, cfg); err == nil {
		t.Fatal("a start whose caller gave up while the proxy was held = nil error, want it refused")
	}
	var wg sync.WaitGroup
	started := make(chan *egressv1.StartResponse, 1)
	wg.Go(func() {
		answer, _ := s.start(t.Context(), cfg)
		started <- answer
	})
	select {
	case answer := <-started:
		t.Fatalf("a start answered %v while the proxy was held, want it to wait", answer)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	wg.Wait()
	if answer := <-started; answer.GetRefusal() == "" {
		t.Errorf("the start that waited = %v, want the start checks' refusal of a proxy with Hide off", answer)
	}
}
