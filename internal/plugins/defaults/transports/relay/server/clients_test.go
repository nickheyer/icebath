package server

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	relayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// clientsOf returns a relay over a fresh settings folder, with its default profile in use and without providers.
func clientsOf(t *testing.T) (*Relay, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	relayconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return &Relay{providers: &provider.Registry{}}, cfg.In("default")
}

// TestUpdatingAClientChangesOnlyWhatItNames verifies that UpdateClient sets a client's rate limit and its providers each on its own, keeps
// its key, starts its rate window over, and refuses an unknown client, a negative limit, an unknown provider and a request naming nothing.
func TestUpdatingAClientChangesOnlyWhatItNames(t *testing.T) {
	r, cfg := clientsOf(t)
	key, err := r.AddClient(cfg, "app-a", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	slot := cfg.Profile() + "\x00app-a"
	r.windows.Store(slot, &window{sent: []time.Time{time.Now()}})
	ten := 10
	updated, err := r.UpdateClient(cfg, "APP-A", nil, false, &ten)
	if err != nil || updated.Name != "app-a" || updated.Limit != 10 || len(updated.Providers) != 0 {
		t.Fatalf("UpdateClient(limit 10) = %+v, %v", updated, err)
	}
	if _, kept := r.windows.Load(slot); kept {
		t.Error("UpdateClient kept the client's rate window")
	}
	if holder, ok := r.holder(cfg, key); !ok || holder.Limit != 10 {
		t.Errorf("the key after UpdateClient = %+v, %v, want it to still work with the new limit", holder, ok)
	}
	updated, err = r.UpdateClient(cfg, "app-a", nil, true, nil)
	if err != nil || updated.Limit != 10 || len(updated.Providers) != 0 {
		t.Errorf("UpdateClient(every provider) = %+v, %v, want the limit kept", updated, err)
	}
	negative := -1
	for _, c := range []struct {
		name      string
		providers []string
		replace   bool
		limit     *int
		refusal   string
	}{
		{"app-b", nil, false, &ten, "Unknown relay client"},
		{"app-a", nil, false, &negative, "Rate limit must be 0"},
		{"app-a", []string{"vendor-a"}, true, nil, "Unknown provider"},
		{"app-a", nil, false, nil, "Give a new rate limit or new providers"},
	} {
		if _, err := r.UpdateClient(cfg, c.name, c.providers, c.replace, c.limit); err == nil || !strings.Contains(err.Error(), c.refusal) {
			t.Errorf("UpdateClient(%+v) = %v, want %q", c, err, c.refusal)
		}
	}
	clients, err := r.Clients(cfg)
	if err != nil || len(clients) != 1 || clients[0].Limit != 10 || !slices.Equal(clients[0].Providers, nil) {
		t.Errorf("Clients() = %+v, %v, want app-a limited to 10 a minute", clients, err)
	}
}

// TestTheBaseURLIsTheRelayRoutes verifies the base URL an application is configured with.
func TestTheBaseURLIsTheRelayRoutes(t *testing.T) {
	if got := BaseURL("127.0.0.1:8652"); got != "http://127.0.0.1:8652/v1" {
		t.Errorf("BaseURL() = %q", got)
	}
}
