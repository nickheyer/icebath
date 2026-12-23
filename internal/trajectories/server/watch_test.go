package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/tokenizers"
	"github.com/lotekrelay/icebath/v2/internal/trajectories"
	trajectoriesaux "github.com/lotekrelay/icebath/v2/internal/trajectories/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	trajectoriesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/trajectories/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/trajectories/v1/trajectoriesv1connect"
)

// compressing starts the trajectories service of a default profile and serves it, with a word tokenizer and a one-line trajectory
// file a dry compression reads without a model.
func compressing(t *testing.T) (svc *service, client trajectoriesv1connect.TrajectoriesServiceClient, input, tok string) {
	t.Helper()
	root := fsx.Resolved(t.TempDir())
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv(config.ManagedDirEnv, filepath.Join(root, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(root, "icebath"))
	providers := provider.New(cfg)
	catalog := models.New(cfg, &providers.Registry)
	ax := auxiliary.New(cfg, &providers.Registry, catalog, nil)
	trajectoriesaux.Register(ax)
	wires := transport.New(cfg)
	creds := credentials.New()
	tk := tokenizers.New(cfg, nil, &wires.Registry, nil)
	tj := trajectories.New(cfg, ax, &providers.Registry, &wires.Registry, &creds.Registry, tk)
	srv := server.New(cfg)
	Register(srv, cfg, tj)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = tj.Hold(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		srv.Close()
	})
	if _, err := tj.Begin(t.Context(), cfg, trajectories.Options{}); err == trajectories.ErrDown {
		t.Fatalf("trajectories service did not start: %v", err)
	}
	tok = filepath.Join(root, "tok")
	if err := os.MkdirAll(tok, 0o755); err != nil {
		t.Fatal(err)
	}
	const tokJSON = `{"added_tokens":[{"id":0,"content":"<unk>","special":true}],"pre_tokenizer":{"type":"Whitespace"},"model":{"type":"WordLevel","vocab":{"<unk>":0,"hello":1},"unk_token":"<unk>"}}`
	if err := os.WriteFile(filepath.Join(tok, "tokenizer.json"), []byte(tokJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	input = filepath.Join(root, "in.jsonl")
	if err := os.WriteFile(input, []byte(`{"conversations":[{"from":"human","value":"hello"}]}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	client = trajectoriesv1connect.NewTrajectoriesServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))
	return &service{config: cfg, trajectories: tj}, client, input, tok
}

// TestWatchFollowsAJobFromStartToRemoval verifies that Watch sends the jobs the profile holds, then listed, then a job as it starts and
// ends, and its ID once it is removed. It also verifies that Compress refuses a sample or a size it does not take with InvalidArgument,
// and that Stop and Continue of a job that is complete are refused with FailedPrecondition.
func TestWatchFollowsAJobFromStartToRemoval(t *testing.T) {
	s, client, input, tok := compressing(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := client.Watch(ctx, &trajectoriesv1.JobsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	received := make(chan *trajectoriesv1.WatchJobsResponse, 64)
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
	next := func(what string) *trajectoriesv1.WatchJobsResponse {
		t.Helper()
		select {
		case got, ok := <-received:
			if !ok {
				t.Fatalf("the watch ended before %s", what)
			}
			return got
		case <-time.After(30 * time.Second):
			t.Fatalf("no message came for %s", what)
		}
		return nil
	}
	if first := next("the end of the jobs"); !first.GetListed() {
		t.Fatalf("first message with no job = %v, want listed", first)
	}
	request := func(options *trajectoriesv1.CompressOptions) error {
		_, err := s.Compress(context.Background(), &trajectoriesv1.CompressRequest{Profile: "default", Options: options})
		return err
	}
	for _, bad := range []struct {
		options *trajectoriesv1.CompressOptions
		want    string
	}{
		{&trajectoriesv1.CompressOptions{Input: input, Tokenizer: tok, Dry: true, Sample: 150}, "Sample percentage must be from 0 to 100."},
		{&trajectoriesv1.CompressOptions{Input: input, Tokenizer: tok, Dry: true, Target: -1}, "cannot be negative"},
		{&trajectoriesv1.CompressOptions{Input: input + ".missing", Tokenizer: tok, Dry: true}, "not found"},
	} {
		if err := request(bad.options); connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("Compress(%v) = %v, want InvalidArgument saying %q", bad.options, err, bad.want)
		}
	}
	if err := request(&trajectoriesv1.CompressOptions{Input: input, Tokenizer: tok, Dry: true}); err != nil {
		t.Fatal(err)
	}
	var id string
	for {
		job := next("the job's end").GetJob()
		if job == nil {
			t.Fatal("a message other than a job came while the job ran")
		}
		id = job.GetId()
		if job.GetState() == trajectories.Done && !job.GetHere() {
			if job.GetTotal() != 1 || job.GetDone() != 1 {
				t.Errorf("finished job = %v, want its one trajectory done", job)
			}
			break
		}
	}
	if _, err := s.Stop(context.Background(), &trajectoriesv1.StopRequest{Profile: "default", Id: id}); connect.CodeOf(err) !=
		connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "nothing to stop") {
		t.Errorf("Stop of a complete job = %v, want FailedPrecondition", err)
	}
	if _, err := s.Continue(context.Background(), &trajectoriesv1.ContinueRequest{Profile: "default", Id: id}); connect.CodeOf(err) !=
		connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "already complete") {
		t.Errorf("Continue of a complete job = %v, want FailedPrecondition", err)
	}
	if _, err := s.Remove(context.Background(), &trajectoriesv1.RemoveRequest{Profile: "default", Id: id}); err != nil {
		t.Fatal(err)
	}
	if removed := next("the removal").GetRemoved(); removed != id {
		t.Errorf("message after Remove = %q, want the job's ID %q", removed, id)
	}
}
