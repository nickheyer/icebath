//go:build !windows

package server_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalserver "github.com/lotekrelay/icebath/v2/internal/terminal/server"
	terminalv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
)

// shellHere runs background commands with this computer's POSIX shell.
type shellHere struct{ terminal.Environment }

func (shellHere) Command(_ context.Context, script, dir string) (terminal.Command, error) {
	return terminal.Command{Argv: []string{"/bin/sh", "-c", script}, Dir: dir, Env: os.Environ()}, nil
}

// watching opens a Watch stream and returns its events as they arrive.
func watching(ctx context.Context, t *testing.T, client terminalv1connect.ProcessServiceClient,
	request *terminalv1.WatchRequest) <-chan *terminalv1.WatchResponse {
	t.Helper()
	stream, err := client.Watch(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan *terminalv1.WatchResponse, 16)
	go func() {
		defer close(events)
		for {
			event, err := stream.Receive()
			if err != nil {
				return
			}
			events <- event
		}
	}()
	return events
}

// next returns the next event of events, failing the test when none comes in time.
func next(t *testing.T, events <-chan *terminalv1.WatchResponse) *terminalv1.WatchResponse {
	t.Helper()
	select {
	case event, ok := <-events:
		if !ok {
			t.Fatal("the stream ended")
		}
		return event
	case <-time.After(10 * time.Second):
		t.Fatal("no event came")
	}
	return nil
}

// Verify a Watch stream lists what exists first, then tells a background process's start and end, while a stream of another session or
// of another profile tells nothing of it.
func TestWatchTellsAStartAndAnEndOfABackgroundProcess(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{"default", "work"} {
		if err := os.MkdirAll(cfg.ProfileDir(profile), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	tm := terminal.New(cfg, hooks.New(cfg))
	t.Cleanup(func() { _ = tm.Close() })
	srv := server.New(cfg)
	t.Cleanup(func() { srv.Close() })
	terminalserver.Register(srv, cfg, tm)
	client := terminalv1connect.NewProcessServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	all := watching(ctx, t, client, &terminalv1.WatchRequest{Profile: "default"})
	if event := next(t, all); !event.GetListed() {
		t.Fatalf("first event of an empty list = %v, want listed", event)
	}
	other := watching(ctx, t, client, &terminalv1.WatchRequest{Profile: "default", SessionId: "s2"})
	elsewhere := watching(ctx, t, client, &terminalv1.WatchRequest{Profile: "work"})
	for _, events := range []<-chan *terminalv1.WatchResponse{other, elsewhere} {
		if event := next(t, events); !event.GetListed() {
			t.Fatalf("first event of an empty list = %v, want listed", event)
		}
	}

	j, err := tm.Jobs.Spawn(ctx, terminal.Launch{Config: cfg, Session: "s1", Command: "sleep 30", Cwd: t.TempDir(), Env: shellHere{}})
	if err != nil {
		t.Fatal(err)
	}
	started := next(t, all).GetStarted()
	if started == nil || started.GetId() != j.ID || started.GetStatus() != "running" || started.GetSessionId() != "s1" {
		t.Fatalf("event after the spawn = %v, want %s started", started, j.ID)
	}
	tm.Jobs.Kill(ctx, cfg, "", j.ID, "test", false)
	ended := next(t, all).GetEnded()
	if ended == nil || ended.GetId() != j.ID || ended.GetStatus() != "exited" {
		t.Fatalf("event after the kill = %v, want %s ended", ended, j.ID)
	}

	// A stream opened now lists the ended process as started and then ended, before listed.
	late := watching(ctx, t, client, &terminalv1.WatchRequest{Profile: "default", SessionId: "s1"})
	if event := next(t, late).GetStarted(); event == nil || event.GetId() != j.ID {
		t.Fatalf("first event of a late stream = %v, want %s started", event, j.ID)
	}
	if event := next(t, late).GetEnded(); event == nil || event.GetId() != j.ID {
		t.Fatalf("second event of a late stream = %v, want %s ended", event, j.ID)
	}
	if event := next(t, late); !event.GetListed() {
		t.Fatalf("third event of a late stream = %v, want listed", event)
	}
	for _, events := range []<-chan *terminalv1.WatchResponse{other, elsewhere} {
		select {
		case event := <-events:
			t.Fatalf("a stream of another session or profile told %v", event)
		case <-time.After(300 * time.Millisecond):
		}
	}
}
