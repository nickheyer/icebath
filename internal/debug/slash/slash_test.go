package slash

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/debug"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/status"
)

func TestDebugShareSlashGuardsConcurrentAndExpiredTokens(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	st := status.New(cfg)
	dg := debug.New(cfg, st)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	var uploads atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	dg.Register(debug.Service{
		Name:  "testpaste",
		Title: "TestPaste",
		Site:  "paste.test",
		Upload: func(context.Context, *http.Client, string, time.Duration) (string, error) {
			uploads.Add(1)
			once.Do(func() { close(started) })
			<-release
			return "https://paste.test/slash-1", nil
		},
	})

	c := &commands{debug: dg, made: map[string]string{}}
	if _, err := c.run(t.Context(), &slash.Call{Config: cfg, SessionID: "s1", Platform: "chat"}); err != nil {
		t.Fatalf("/debug failed: %v", err)
	}
	c.mu.Lock()
	token := c.made["s1"]
	c.mu.Unlock()
	if token == "" {
		t.Fatal("expected /debug to store a session token")
	}

	type result struct {
		out string
		err error
	}
	first := make(chan result, 1)
	go func() {
		out, err := c.run(t.Context(), &slash.Call{Config: cfg, SessionID: "s1", Platform: "chat", Argument: "share"})
		first <- result{out: out, err: err}
	}()

	<-started
	_, err := c.run(t.Context(), &slash.Call{Config: cfg, SessionID: "s1", Platform: "chat", Argument: "share"})
	if !errors.Is(err, debug.ErrSharing) || !strings.Contains(err.Error(), "being uploaded already") {
		t.Fatalf("second /debug share error = %v, want ErrSharing mentioning 'being uploaded already'", err)
	}
	c.mu.Lock()
	still := c.made["s1"]
	c.mu.Unlock()
	if still != token {
		t.Fatalf("session token after ErrSharing = %q, want %q kept", still, token)
	}

	close(release)
	got := <-first
	if got.err != nil {
		t.Fatalf("first /debug share failed: %v", got.err)
	}
	if uploads.Load() != 1 {
		t.Fatalf("upload count = %d, want 1", uploads.Load())
	}
	if !strings.Contains(got.out, "https://paste.test/slash-1") {
		t.Fatalf("first /debug share output missing URL: %q", got.out)
	}

	// An expired token must be cleared from the session map.
	c.mu.Lock()
	c.made["s2"] = "expired-token"
	c.mu.Unlock()
	if _, err := c.run(t.Context(), &slash.Call{Config: cfg, SessionID: "s2", Platform: "chat", Argument: "share"}); !errors.Is(err, debug.ErrExpired) {
		t.Fatalf("expired /debug share error = %v, want ErrExpired", err)
	}
	c.mu.Lock()
	_, kept := c.made["s2"]
	c.mu.Unlock()
	if kept {
		t.Fatal("expired session token was not forgotten")
	}
}
