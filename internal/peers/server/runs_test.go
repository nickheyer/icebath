package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/peers"
	"github.com/lotekrelay/icebath/v2/internal/server"
	peersv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/peers/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/peers/v1/peersv1connect"
)

// remote serves the runs API of another icebath server: POST /v1/runs starts run_1, GET /v1/runs/run_1 answers its status, and GET
// /v1/runs/run_1/events sends an event each time the status moves, ending once the run has ended.
type remote struct {
	mu      sync.Mutex
	status  string
	output  string
	changed chan struct{}
}

// set moves the run to status with output, and wakes every event stream.
func (r *remote) set(status, output string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status, r.output = status, output
	close(r.changed)
	r.changed = make(chan struct{})
}

func (r *remote) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	r.mu.Lock()
	status, output, changed := r.status, r.output, r.changed
	r.mu.Unlock()
	switch {
	case request.Method == http.MethodPost && request.URL.Path == "/v1/runs":
		json.NewEncoder(w).Encode(map[string]any{"run_id": "run_1", "status": "queued"})
	case request.URL.Path == "/v1/runs/run_1":
		json.NewEncoder(w).Encode(map[string]any{"run_id": "run_1", "status": status, "session_id": "s1", "output": output})
	case request.URL.Path == "/v1/runs/run_1/events":
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, ": open\n\n")
		flusher.Flush()
		for seq := 1; !peers.Finished(status); seq++ {
			select {
			case <-request.Context().Done():
				return
			case <-changed:
			}
			fmt.Fprintf(w, "id: %d\ndata: {}\n\n", seq)
			flusher.Flush()
			r.mu.Lock()
			status, changed = r.status, r.changed
			r.mu.Unlock()
		}
	default:
		http.NotFound(w, request)
	}
}

// keeping returns a default profile with the peer spark at address and its key, and the peers host, closed when the test ends.
func keeping(t *testing.T, dir, address string) (*config.Config, *peers.Peers) {
	t.Helper()
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	store := peers.New(cfg)
	t.Cleanup(func() { store.Close() })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if address != "" {
		if _, _, err := store.Save(cfg.In("default"), peers.Peer{Name: "spark", URL: address}, "the-key"); err != nil {
			t.Fatal(err)
		}
	}
	return cfg, store
}

// TestRunsStartedOnPeersAreKeptFollowedAndStreamed verifies that a run started on a peer is kept in the profile, followed through the
// peer's events until it ends, streamed by Watch after the runs kept when it began and listed, listed by Runs and /peers runs, kept
// through a restart, and forgotten by Forget and /peers forget.
func TestRunsStartedOnPeersAreKeptFollowedAndStreamed(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	peer := &remote{status: "queued", changed: make(chan struct{})}
	far := httptest.NewServer(peer)
	t.Cleanup(far.Close)
	cfg, store := keeping(t, dir, far.URL)
	s := &service{config: cfg, verbs: &Verbs{config: cfg, peers: store}}
	srv := server.New(cfg)
	srv.Register(s)
	t.Cleanup(func() { srv.Close() })
	client := peersv1connect.NewPeersServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := client.Watch(ctx, &peersv1.WatchRunsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	received := make(chan *peersv1.WatchRunsResponse, 64)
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
	next := func(what string) *peersv1.WatchRunsResponse {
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
	if first := next("the end of the kept runs"); !first.GetListed() {
		t.Fatalf("first message with no run kept = %v, want listed", first)
	}
	started, err := s.Run(context.Background(), &peersv1.RunRequest{Profile: "default", Target: "spark", Text: "Summarize the logs."})
	if err != nil || started.GetRun() != "run_1" {
		t.Fatalf("Run = %v, %v", started, err)
	}
	peer.set("running", "")
	peer.set("completed", "All quiet.")
	for {
		run := next("the run's end").GetRun()
		if run == nil {
			t.Fatal("a message other than a run came while the run went on")
		}
		if run.GetTarget() != "spark" || run.GetText() != "Summarize the logs." || run.GetStarted() == nil {
			t.Fatalf("run = %v", run)
		}
		if run.GetFinished() && !run.GetFollowed() {
			if run.GetStanding().GetOutput() != "All quiet." || run.GetStanding().GetSession() != "s1" {
				t.Errorf("finished run = %v, want its output and session", run)
			}
			break
		}
	}
	listed, err := s.Runs(context.Background(), &peersv1.RunsRequest{Profile: "default", Target: "spark"})
	if err != nil || len(listed.GetRuns()) != 1 || listed.GetRuns()[0].GetStanding().GetStatus() != "completed" {
		t.Fatalf("Runs = %v, %v", listed, err)
	}
	v := &Verbs{config: cfg, peers: store}
	said, _, err := v.Run(context.Background(), From{Config: cfg.In("default"), Chat: true, Limited: true}, "runs spark")
	if err != nil || !strings.Contains(said, "run_1 on spark: completed") || !strings.Contains(said, "Summarize the logs.") {
		t.Errorf("/peers runs spark from a restricted chat sender = %q, %v, want the run listed", said, err)
	}
	if _, _, err := v.Run(context.Background(), From{Config: cfg.In("default"), Chat: true, Limited: true}, "forget spark run_1"); err == nil ||
		!strings.Contains(err.Error(), "Only command admins") {
		t.Errorf("/peers forget from a restricted chat sender = %v, want it refused", err)
	}

	// Another server on the same settings folder reads the run as this one left it.
	again, restarted := keeping(t, dir, "")
	kept, err := restarted.Runs(again.In("default"), "")
	if err != nil || len(kept) != 1 || !kept[0].Finished() || kept[0].Standing.Output != "All quiet." {
		t.Fatalf("runs after a restart = %+v, %v", kept, err)
	}

	forgot, err := s.Forget(context.Background(), &peersv1.ForgetRequest{Profile: "default", Target: "spark", Run: "run_1"})
	if err != nil || !forgot.GetForgot() {
		t.Fatalf("Forget = %v, %v", forgot, err)
	}
	if gone := next("the forgotten run").GetForgotten(); gone.GetRun() != "run_1" {
		t.Errorf("message after Forget = %v, want run_1 forgotten", gone)
	}
	if said, _, err := v.Run(context.Background(), From{Config: cfg.In("default")}, "forget spark run_1"); err == nil ||
		!strings.Contains(err.Error(), "No run run_1") {
		t.Errorf("/peers forget of a run already forgotten = %q, %v", said, err)
	}
}
