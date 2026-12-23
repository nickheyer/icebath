// Package gatewaytest provides test configuration and detached link helpers for chat app adapters.
package gatewaytest

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// Config creates an isolated test config in a temporary directory with values applied. The masker learns what the keys of the
// registered chat app look like the way the kernel hands a plugin's declaration over.
func Config(t *testing.T, register func(cfg *config.Config), values map[string]any) *config.Config {
	t.Helper()
	dir := t.TempDir()
	// Isolate managed configuration inside the test directory.
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: gatewayconfig.Key, Title: "Chat apps"}})
	register(cfg)
	masks := redact.New()
	masks.Declaring(cfg.CredentialShapes)
	masks.Refresh()
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	for key, value := range values {
		if err := cfg.Set(key, value); err != nil {
			t.Fatalf("set %s: %v", key, err)
		}
	}
	t.Cleanup(func() {
		cfg.Close()
		redact.New().Refresh()
	})
	return cfg
}

// Heard captures messages, disconnect errors, and user notices emitted by a test adapter link.
type Heard struct {
	// Messages received from the adapter in arrival order.
	Messages chan gateway.Message
	// Disconnect errors reported by the adapter.
	Lost chan error
	// User-facing notices reported by the adapter.
	Told chan string
}

// Next returns the next received message or fails the test on timeout.
func (h *Heard) Next(t *testing.T) gateway.Message {
	t.Helper()
	select {
	case message := <-h.Messages:
		return message
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for message")
		return gateway.Message{}
	}
}

// Link starts an unmanaged gateway link for platform and returns it with a Heard observer.
func Link(t *testing.T, cfg *config.Config, platform gateway.Platform) (*gateway.Link, *Heard) {
	t.Helper()
	heard := &Heard{Messages: make(chan gateway.Message, 64), Lost: make(chan error, 4), Told: make(chan string, 16)}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	link := gateway.Detached(ctx, cfg, platform, func(message gateway.Message) { heard.Messages <- message },
		func(err error) { heard.Lost <- err }, func(text string) { heard.Told <- text })
	return link, heard
}

// Platform registers an adapter and returns its single registered platform, failing if count != 1.
func Platform(t *testing.T, register func(registry *gateway.Registry)) gateway.Platform {
	t.Helper()
	platforms := Platforms(t, register)
	if len(platforms) != 1 {
		t.Fatalf("adapter registered %d chat apps, want 1", len(platforms))
	}
	return platforms[0]
}

// Platforms registers an adapter and returns all registered platforms.
func Platforms(t *testing.T, register func(registry *gateway.Registry)) []gateway.Platform {
	t.Helper()
	registry := new(gateway.Registry)
	register(registry)
	return registry.Platforms(nil)
}
