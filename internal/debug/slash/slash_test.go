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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/debug"
	debugconfig "github.com/lotekrelay/icebath/v2/internal/debug/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/status"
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

	c := &commands{debug: dg, made: map[string]prepared{}}
	if _, err := c.run(t.Context(), &slash.Call{Config: cfg, SessionID: "s1", Platform: "chat"}); err != nil {
		t.Fatalf("/debug failed: %v", err)
	}
	c.mu.Lock()
	token := c.made["s1"].token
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
	still := c.made["s1"].token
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
	c.made["s2"] = prepared{token: "expired-token", cfg: cfg}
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

// TestDebugTakesAProfileACountOfLinesAndThePastesAlias verifies that /debug prepares the report of the profile an "@profile" prefix
// names, so /debug share shares it with that profile's paste settings, that a positive count sets the log lines (capped at the most a
// report takes), that pastes lists the pending pastes as pending does, and that a profile that does not exist is refused.
func TestDebugTakesAProfileACountOfLinesAndThePastesAlias(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	st := status.New(cfg)
	c := &commands{debug: debug.New(cfg, st), made: map[string]prepared{}}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"default", "work"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.run(t.Context(), &slash.Call{Config: cfg, SessionID: "s1", Platform: "chat", Argument: "@work 25"}); err != nil {
		t.Fatalf("/debug @work 25 = %v", err)
	}
	c.mu.Lock()
	made := c.made["s1"]
	c.mu.Unlock()
	if made.token == "" || made.cfg == nil || made.cfg.Profile() != "work" {
		t.Fatalf("/debug @work kept %+v, want a report about the profile work", made)
	}
	if _, err := c.run(t.Context(), &slash.Call{Config: cfg, SessionID: "s2", Platform: "chat", Argument: "@missing"}); err == nil {
		t.Fatal("/debug @missing = nil, want the profile refused")
	}
	for _, argument := range []string{"pending", "pastes"} {
		said, err := c.run(t.Context(), &slash.Call{Config: cfg, SessionID: "s3", Platform: "chat", Argument: argument})
		if err != nil || said != "No shared reports are pending deletion." {
			t.Errorf("/debug %s = %q, %v, want the pending pastes", argument, said, err)
		}
	}
	for words, want := range map[string]struct {
		full, local bool
		lines       int
		fails       bool
	}{
		"":             {},
		"full":         {full: true},
		"40":           {lines: 40},
		"full 40":      {full: true, lines: 40},
		"40 full":      {full: true, lines: 40},
		"local 12":     {local: true, lines: 12},
		"99999":        {lines: debugconfig.LinesMost},
		"0":            {fails: true},
		"-3":           {fails: true},
		"full full":    {fails: true},
		"full local":   {fails: true},
		"12 local":     {fails: true},
		"40 50":        {fails: true},
		"frobnicate":   {fails: true},
		"local full 3": {fails: true},
	} {
		full, local, lines, err := reporting(strings.Fields(words))
		if (err != nil) != want.fails || err == nil && (full != want.full || local != want.local || lines != want.lines) {
			t.Errorf("reporting(%q) = (%v, %v, %d, %v), want %+v", words, full, local, lines, err, want)
		}
	}
}
