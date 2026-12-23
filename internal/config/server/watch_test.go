package server

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/server"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// TestWatchStartsWithTheValueOfEveryKey verifies that ConfigService.Watch sends the value of every watched key, each key once, in its
// first message before anything changes, and then only the keys whose values changed.
func TestWatchStartsWithTheValueOfEveryKey(t *testing.T) {
	_, cfg := rulesFixture(t)
	srv := server.New(cfg)
	Register(srv, cfg, &provider.Registry{}, &keeper{}, nil, nil)
	t.Cleanup(func() { srv.Close() })
	if err := cfg.Set("net.tries", 5); err != nil {
		t.Fatal(err)
	}
	client := configv1connect.NewConfigServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := client.Watch(ctx, &configv1.WatchRequest{Profile: "default", Keys: []string{"net.tries", "net.home", "net.tries"}})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	received := make(chan *configv1.WatchResponse, 8)
	go func() {
		defer close(received)
		for {
			got, err := stream.Receive()
			if err != nil {
				return
			}
			received <- got
		}
	}()
	next := func(what string) *configv1.WatchResponse {
		t.Helper()
		select {
		case got, ok := <-received:
			if !ok {
				t.Fatalf("the watch ended before %s", what)
			}
			return got
		case <-time.After(10 * time.Second):
			t.Fatalf("no message came for %s", what)
		}
		return nil
	}
	first := next("the first message")
	values := map[string]string{}
	for _, change := range first.GetChanges() {
		values[change.GetKey()] = change.GetJson()
	}
	if _, home := values["net.home"]; len(first.GetChanges()) != 2 || values["net.tries"] != "5" || !home {
		t.Fatalf("first message = %v, want net.tries at 5 and net.home, each once", first.GetChanges())
	}
	if err := cfg.Set("net.tries", 7); err != nil {
		t.Fatal(err)
	}
	changed := next("the change")
	if len(changed.GetChanges()) != 1 || changed.GetChanges()[0].GetKey() != "net.tries" || changed.GetChanges()[0].GetJson() != "7" {
		t.Errorf("message after the change = %v, want net.tries alone at 7", changed.GetChanges())
	}
}
