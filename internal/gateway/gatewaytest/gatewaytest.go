// Package gatewaytest gives the tests of a chat app's adapter what the host of the chat apps would: the settings of a profile of the
// test's own, and a connection whose messages the test reads
package gatewaytest

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// Settings of a profile kept in a folder of the test, with the sections register adds and the values given set
func Config(t *testing.T, register func(cfg *config.Config), values map[string]any) *config.Config {
	t.Helper()
	dir := t.TempDir()
	// The administrator's folder is one of the test's own, and no package manager keeps the settings
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: gatewayconfig.Key, Title: "Chat apps"}})
	register(cfg)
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
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

// What a connection made for a test hears
type Heard struct {
	// Messages the adapter handed on, in the order they came
	Messages chan gateway.Message
	// Why the adapter said the connection is lost
	Lost chan error
	// What the adapter told the person
	Told chan string
}

// The next message the adapter hands on, the test failed when none comes within a few seconds
func (h *Heard) Next(t *testing.T) gateway.Message {
	t.Helper()
	select {
	case message := <-h.Messages:
		return message
	case <-time.After(5 * time.Second):
		t.Fatal("no message arrived")
		return gateway.Message{}
	}
}

// A connection of the profile of the settings to the app, kept by no host: it ends with the test
func Link(t *testing.T, cfg *config.Config, platform gateway.Platform) (*gateway.Link, *Heard) {
	t.Helper()
	heard := &Heard{Messages: make(chan gateway.Message, 64), Lost: make(chan error, 4), Told: make(chan string, 16)}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	link := gateway.Detached(ctx, cfg, platform, func(message gateway.Message) { heard.Messages <- message },
		func(err error) { heard.Lost <- err }, func(text string) { heard.Told <- text })
	return link, heard
}

// The one chat app the registrar registers, as an adapter's Register hands it to the registry
func Platform(t *testing.T, register func(registry *gateway.Registry)) gateway.Platform {
	t.Helper()
	platforms := Platforms(t, register)
	if len(platforms) != 1 {
		t.Fatalf("the adapter registered %d chat apps, want one", len(platforms))
	}
	return platforms[0]
}

// The chat apps an adapter registers, for one that registers more than one
func Platforms(t *testing.T, register func(registry *gateway.Registry)) []gateway.Platform {
	t.Helper()
	registry := new(gateway.Registry)
	register(registry)
	return registry.Platforms(nil)
}
