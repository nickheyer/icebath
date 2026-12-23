package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	mediacacheconfig "github.com/lotekrelay/icebath/v2/internal/mediacache/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	processes "github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	messagingv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/messaging/v1"
)

// chatApp is the name of the chat app these tests connect.
const chatApp = "testapp"

// wire is a chat app connection that records the messages posted and the reactions marked through it.
type wire struct {
	mu        sync.Mutex
	posted    []string
	reactions []string
}

func (w *wire) Send(_ context.Context, chat gateway.Chat, message gateway.Outgoing) (gateway.Sent, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.posted = append(w.posted, chat.ID+" "+message.Text)
	return gateway.Sent{IDs: []string{"m" + strconv.Itoa(len(w.posted))}}, nil
}

func (w *wire) React(_ context.Context, chat gateway.Chat, id, emoji string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reactions = append(w.reactions, chat.ID+" "+id+" "+emoji)
	return nil
}

func (w *wire) Unreact(_ context.Context, chat gateway.Chat, id, emoji string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reactions = slices.DeleteFunc(w.reactions, func(mark string) bool { return mark == chat.ID+" "+id+" "+emoji })
	return nil
}

func (w *wire) Close() error { return nil }

// counts returns how many messages and reactions went through the connection.
func (w *wire) counts() (posted, reactions int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.posted), len(w.reactions)
}

// messaging starts a chat gateway over a fresh settings folder with one chat app turned on, whose connection is conn, waits until the
// app is connected, and returns the messaging service over that gateway.
func messaging(t *testing.T, conn *wire) *service {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() {
		cfg.Close()
		redact.New().Refresh()
	})
	self, err := processes.Join(dir, processes.Process{Purpose: processes.AsEmbedded})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { self.Close() })
	stores := sessions.New(cfg, nil)
	stores.Running(self)
	t.Cleanup(func() { stores.Close() })
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&stores.Registry, cfg)
	mediacacheconfig.Register(cfg)
	points := hooks.New(cfg)
	shells := terminal.New(cfg, points)
	t.Cleanup(func() { shells.Close() })
	toolset := tools.New(cfg, points)
	host := runner.New(cfg, &toolset.Registry, &stores.Registry, shells)
	t.Cleanup(func() { host.Close() })
	g := gateway.New(cfg, host, &stores.Registry, &toolset.Registry, access.New(cfg), shells, points, nil)
	t.Cleanup(func() { g.Close() })
	dial := func(context.Context, *gateway.Link) (gateway.Connection, error) { return conn, nil }
	platform := gateway.Platform{Name: chatApp, Title: "Test App", Connect: dial}
	cfg.Register(config.Sections{{Key: gatewayconfig.Platform(chatApp), Parent: gatewayconfig.Key, Title: platform.Title,
		Settings: slices.Concat(gatewayconfig.Common(chatApp, platform.Title, gatewayconfig.Has{}),
			access.Settings(gatewayconfig.Platform(chatApp), platform.Access))}})
	g.Register(platform)
	masks := redact.New()
	masks.Declaring(cfg.CredentialShapes)
	masks.Refresh()
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]any{gatewayconfig.Enabled(chatApp): true, gatewayconfig.HomeTipped(chatApp): true} {
		if err := cfg.Set(key, value); err != nil {
			t.Fatalf("setting %s: %v", key, err)
		}
	}
	moved := make(chan struct{}, 1)
	defer g.Listen(func(string) {
		select {
		case moved <- struct{}{}:
		default:
		}
	})()
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- g.Start(ctx, host) }()
	t.Cleanup(func() {
		stop()
		<-served
	})
	deadline := time.After(30 * time.Second)
	for {
		for _, status := range g.Statuses("default") {
			if status.Platform.Name == chatApp && status.State == gateway.Connected {
				return &service{config: cfg, apps: &g.Registry}
			}
		}
		select {
		case <-moved:
		case <-time.After(100 * time.Millisecond):
		case <-deadline:
			t.Fatalf("the chat app did not connect: %+v", g.Statuses("default"))
		}
	}
}

// TestSendPostsOncePerRequestID verifies that Send sent again with the same request ID gets the first answer and posts the message once,
// while another request ID and a request with no request ID each post it again.
func TestSendPostsOncePerRequestID(t *testing.T) {
	conn := &wire{}
	s := messaging(t, conn)
	ctx := t.Context()
	send := func(id string) *messagingv1.SendResponse {
		t.Helper()
		answer, err := s.Send(ctx, &messagingv1.SendRequest{Target: chatApp + ":chat-1", Message: "The build passed.", RequestId: id})
		if err != nil {
			t.Fatalf("sending with request ID %q: %v", id, err)
		}
		return answer
	}
	first, again := send("send-a"), send("send-a")
	if posted, _ := conn.counts(); !proto.Equal(first, again) || posted != 1 || first.GetMessageId() != "m1" {
		t.Fatalf("Send sent twice with send-a = %v then %v after %d posts, want the first answer twice and one post", first, again, posted)
	}
	if other := send("send-b"); other.GetMessageId() != "m2" {
		t.Errorf("Send with send-b = %v, want a second post", other)
	}
	if bare := send(""); bare.GetMessageId() != "m3" {
		t.Errorf("Send with no request ID = %v, want a third post", bare)
	}
}

// TestReactMarksOncePerRequestID verifies that React sent again with the same request ID gets the first answer and marks the message
// once, while another request ID and a request with no request ID each mark it again.
func TestReactMarksOncePerRequestID(t *testing.T) {
	conn := &wire{}
	s := messaging(t, conn)
	ctx := t.Context()
	react := func(id string) *messagingv1.ReactResponse {
		t.Helper()
		answer, err := s.React(ctx, &messagingv1.ReactRequest{Target: chatApp + ":chat-1", MessageId: "m7", Emoji: "thumbsup",
			RequestId: id})
		if err != nil {
			t.Fatalf("reacting with request ID %q: %v", id, err)
		}
		return answer
	}
	first, again := react("react-a"), react("react-a")
	if _, reactions := conn.counts(); !proto.Equal(first, again) || reactions != 1 || first.GetMessageId() != "m7" {
		t.Fatalf("React sent twice with react-a = %v then %v after %d reactions, want the first answer twice and one reaction", first,
			again, reactions)
	}
	react("react-b")
	if _, reactions := conn.counts(); reactions != 2 {
		t.Errorf("React with react-b made %d reactions in all, want 2", reactions)
	}
	react("")
	if _, reactions := conn.counts(); reactions != 3 {
		t.Errorf("React with no request ID made %d reactions in all, want 3", reactions)
	}
}
