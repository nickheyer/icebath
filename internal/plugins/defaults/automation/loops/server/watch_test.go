package server

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/server"
	loopsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/loops/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/loops/v1/loopsv1connect"
)

// TestWatchSendsLoopsOnceEachTimeTheyChange verifies that Watch sends the profile's loops and heartbeats at once and again after each
// change, and sends nothing for a write of the loops file that changes nothing.
func TestWatchSendsLoopsOnceEachTimeTheyChange(t *testing.T) {
	loops, cfg, session := loopsAt(t)
	srv := server.New(cfg)
	srv.Register(&service{config: cfg, loops: loops})
	rpc := loopsv1connect.NewLoopsServiceClient(client.InProcess(srv.Services, client.NewIdentity("default")))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stream, err := rpc.Watch(ctx, &loopsv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if len(first.GetLoops()) != 0 {
		t.Fatalf("first Watch answer = %v, want no loops", first.GetLoops())
	}
	if _, err := loops.SetHeartbeat(t.Context(), cfg, session, time.Hour, "check in", nil); err != nil {
		t.Fatal(err)
	}
	second, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if got := second.GetLoops(); len(got) != 1 || got[0].GetKind() != KindHeartbeat || got[0].GetState() != active {
		t.Fatalf("second Watch answer = %v, want the active heartbeat", got)
	}
	if got := second.GetLoops()[0].GetActions(); !slices.Equal(got, []string{ActionPause, ActionStop, ActionWritable}) {
		t.Errorf("actions of an active heartbeat = %v, want [pause stop writable]", got)
	}
	// Writing the file again unchanged sends nothing, so the next answer is the pause.
	path := loops.storeOf(cfg).path()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second)
	if _, err := loops.Control(t.Context(), cfg, session, KindHeartbeat, verbPause); err != nil {
		t.Fatal(err)
	}
	third, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if got := third.GetLoops(); len(got) != 1 || got[0].GetState() != paused {
		t.Fatalf("third Watch answer = %v, want the paused heartbeat (an unchanged answer was sent again)", got)
	}
	if got := third.GetLoops()[0].GetActions(); !slices.Equal(got, []string{ActionResume, ActionStop, ActionWritable}) {
		t.Errorf("actions of a paused heartbeat = %v, want [resume stop writable]", got)
	}
}

// TestWatchTellsALoopsFileThatStaysUnreadable verifies that a loops file edited into something that is not JSON keeps the stream open
// with the entries last read and the problem, that the next answer once it reads again clears the problem, and that List and a new
// Watch refuse such a file with FailedPrecondition.
func TestWatchTellsALoopsFileThatStaysUnreadable(t *testing.T) {
	loops, cfg, session := loopsAt(t)
	srv := server.New(cfg)
	srv.Register(&service{config: cfg, loops: loops})
	rpc := loopsv1connect.NewLoopsServiceClient(client.InProcess(srv.Services, client.NewIdentity("default")))
	if _, err := loops.SetHeartbeat(t.Context(), cfg, session, time.Hour, "check in", nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stream, err := rpc.Watch(ctx, &loopsv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if len(first.GetLoops()) != 1 || first.GetProblem() != "" {
		t.Fatalf("first Watch answer = %v, want the heartbeat and no problem", first)
	}
	path := loops.storeOf(cfg).path()
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A file written a moment ago is read again once it settles, so the problem arrives a few seconds after the write.
	written := func(data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	written([]byte("{ not json"))
	broken, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if len(broken.GetLoops()) != 1 || broken.GetLoops()[0].GetPrompt() != "check in" ||
		!strings.Contains(broken.GetProblem(), "Cannot read loops file") {
		t.Fatalf("Watch answer for an unreadable file = %v, want the heartbeat last read and the problem", broken)
	}
	if _, err := rpc.List(t.Context(), &loopsv1.ListRequest{}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("List of an unreadable file = %v, want FailedPrecondition", err)
	}
	again, err := rpc.Watch(ctx, &loopsv1.ListRequest{})
	if err == nil {
		defer again.Close()
		_, err = again.Receive()
	}
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("a new Watch of an unreadable file = %v, want FailedPrecondition", err)
	}
	written(good)
	mended, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if len(mended.GetLoops()) != 1 || mended.GetProblem() != "" {
		t.Fatalf("Watch answer once the file reads again = %v, want the heartbeat and no problem", mended)
	}
}
