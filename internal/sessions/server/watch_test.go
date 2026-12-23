package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
)

// servedClient starts a SessionService on a SQLite store in the default profile and returns a client of it in this process.
func servedClient(t *testing.T) sessionsv1connect.SessionServiceClient {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	stores := sessions.New(cfg, nil)
	self, err := running.Join(cfg.Dir(), running.Process{Purpose: running.AsServer})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { self.Close() })
	stores.Running(self)
	sqliteconfig.Register(cfg)
	terminalconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
	sqlitesessions.Register(&stores.Registry, cfg)
	srv := server.New(cfg)
	Register(srv, cfg, stores, nil, nil, nil, nil, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stores.Close()
		cfg.Close()
	})
	return sessionsv1connect.NewSessionServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))
}

// TestWatchSaysWhenItIsOpen verifies that a watch first sends a message that marks it open and names no session, and then tells of a
// session created after that message.
func TestWatchSaysWhenItIsOpen(t *testing.T) {
	client := servedClient(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	stream, err := client.Watch(ctx, &sessionsv1.WatchRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil || !first.GetOpened() || len(first.GetIds()) != 0 {
		t.Fatalf("first watch message = (%v, %v), want one that marks the stream open and names no session", first, err)
	}
	created, err := client.Create(ctx, &sessionsv1.CreateRequest{Directory: t.TempDir(), Title: "Watched"})
	if err != nil {
		t.Fatal(err)
	}
	for {
		said, err := stream.Receive()
		if err != nil {
			t.Fatalf("watch ended with %v before it told of session %s", err, created.GetSession().GetId())
		}
		if said.GetOpened() {
			t.Fatalf("a later watch message %v marks the stream open again", said)
		}
		if len(said.GetIds()) == 0 || slices.Contains(said.GetIds(), created.GetSession().GetId()) {
			return
		}
	}
}

// TestARefusedRewindSaysWhyInItsOwnWords verifies that the refusal of a rewind to a message a compaction summary folded away carries the
// sentence a person reads, in the process and as a client receives it, so no client words it itself.
func TestARefusedRewindSaysWhyInItsOwnWords(t *testing.T) {
	refused := fault.Refuse(fault.ReasonInvalidParams, "target_message_id", authority.CompactedTargetDetail)
	want := "Cannot rewind to a message that was already folded into a compaction summary. Select a message after the summary instead."
	if refused.Error() != want {
		t.Errorf("refusal says %q, want %q", refused.Error(), want)
	}
	store := &chained{held: map[string]*sessionsv1.Session{"seg-1": {Id: "seg-1", Profile: "default"}}, broken: refused}
	_, err := chainedService(t, store).Resolve(t.Context(), &sessionsv1.ResolveRequest{Ref: "seg-1", Tip: true})
	sent, ok := errors.AsType[*connect.Error](err)
	if !ok || sent.Code() != connect.CodeInvalidArgument || sent.Message() != want {
		t.Fatalf("the service answered %v, want InvalidArgument saying %q", err, want)
	}
	if again, ok := fault.Refused(sent); !ok || again.Error() != want {
		t.Errorf("the refusal a client rebuilds says %v, want %q", again, want)
	}
	if plain := fault.Refuse(fault.ReasonInvalidParams, "target_message_id", "no such message"); plain.Error() == want {
		t.Error("an invalid rewind for another reason is told it targets a summarized message")
	}
}
