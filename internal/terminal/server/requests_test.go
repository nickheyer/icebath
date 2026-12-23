//go:build !windows

package server_test

import (
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalserver "github.com/lotekrelay/icebath/v2/internal/terminal/server"
	terminalv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
)

// processes returns the ProcessService client of the server of a fresh settings folder whose default profile is in use, its settings,
// and the command host it runs.
func processes(t *testing.T) (terminalv1connect.ProcessServiceClient, *config.Config, *terminal.Terminal) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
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
	return terminalv1connect.NewProcessServiceClient(connect.NewClient(connectinprocess.New(srv.Services()))), cfg, tm
}

// TestKillAndStopAnswerARepeatOnce verifies that a Kill or a Stop sent again with the same request ID gets the first answer, the one that
// killed the processes, and that another request ID and none run again and are answered for processes that already ended.
func TestKillAndStopAnswerARepeatOnce(t *testing.T) {
	client, cfg, tm := processes(t)
	ctx := t.Context()
	spawn := func(session string) string {
		t.Helper()
		j, err := tm.Jobs.Spawn(ctx, terminal.Launch{Config: cfg, Session: session, Command: "sleep 30", Cwd: t.TempDir(), Env: shellHere{}})
		if err != nil {
			t.Fatal(err)
		}
		return j.ID
	}

	id := spawn("s-kill")
	killing := func(request string) (*terminalv1.KillResponse, error) {
		return client.Kill(ctx, &terminalv1.KillRequest{Id: id, RequestId: request})
	}
	first, err := killing("request-a")
	if err != nil || first.GetStatus() != "killed" {
		t.Fatalf("the first Kill = (%v, %v), want the process killed", first, err)
	}
	again, err := killing("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("Kill sent again with its request ID = (%v, %v), want the first answer %v", again, err, first)
	}
	for _, request := range []string{"request-b", ""} {
		if reply, err := killing(request); err != nil || reply.GetStatus() == "killed" {
			t.Errorf("Kill with request ID %q = (%v, %v), want it run again for a process that already ended", request, reply, err)
		}
	}

	spawn("s-stop")
	spawn("s-stop")
	stopping := func(request string) (*terminalv1.StopResponse, error) {
		return client.Stop(ctx, &terminalv1.StopRequest{SessionId: "s-stop", RequestId: request})
	}
	stopped, err := stopping("request-a")
	if err != nil || stopped.GetKilled() != 2 {
		t.Fatalf("the first Stop = (%v, %v), want both processes killed", stopped, err)
	}
	repeated, err := stopping("request-a")
	if err != nil || !proto.Equal(stopped, repeated) {
		t.Errorf("Stop sent again with its request ID = (%v, %v), want the first answer %v", repeated, err, stopped)
	}
	for _, request := range []string{"request-b", ""} {
		if reply, err := stopping(request); err != nil || reply.GetKilled() != 0 {
			t.Errorf("Stop with request ID %q = (%v, %v), want it run again and nothing left to kill", request, reply, err)
		}
	}
}
