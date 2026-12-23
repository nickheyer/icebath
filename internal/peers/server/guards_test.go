package server

import (
	"context"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/peers"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	peersv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/peers/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/peers/v1/peersv1connect"
)

// TestSavingWhereAPeersKeyGoesIsKeptToTheUser verifies that saving a peer, which saves another server's key and the address it is sent
// to, needs CanLower through PeersService.Save and through /peers add and set run by Command, and is refused to a guarded sender, before
// anything is saved, and that Command says the refusal in its own words.
func TestSavingWhereAPeersKeyGoesIsKeptToTheUser(t *testing.T) {
	want := map[string]string{peersv1connect.PeersServiceSaveProcedure: server.CanLower}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	store := peers.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	profile := cfg.In("default")
	if _, _, err := store.Save(profile, peers.Peer{Name: "spark", URL: "http://spark.lan:7433"}, ""); err != nil {
		t.Fatal(err)
	}
	v := &Verbs{config: cfg, peers: store}
	from := From{Config: profile}
	lines := []string{"add dusk http://dusk.lan:7433", "set spark --address http://elsewhere.lan:7433"}
	const unproven = "icebath cannot verify that you started this client."
	guarded := tools.WithGuard(context.Background(), unproven)
	for _, line := range lines {
		if said, _, err := v.Run(guarded, from, line); err == nil || !strings.Contains(err.Error(), unproven) {
			t.Errorf("/peers %s from a guarded sender = %q, %v, want it refused", line, said, err)
		}
	}
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		for _, line := range lines {
			if said, _, err := v.Run(ctx, from, line); err == nil || !strings.Contains(err.Error(), "does not allow") {
				t.Errorf("/peers %s through a ticket without CanLower = %q, %v, want it refused", line, said, err)
			}
			told, err := (&service{config: cfg, verbs: v}).Command(ctx, &peersv1.CommandRequest{Profile: "default", Words: line})
			if err != nil || !strings.HasPrefix(told.GetOutput(), "This connection's ticket does not allow") {
				t.Errorf("PeersService.Command %s through a ticket without CanLower = %v, %v, want the refusal in its own words", line, told, err)
			}
		}
	})
	got, err := store.Peer(profile, "spark")
	if err != nil || got.URL != "http://spark.lan:7433" {
		t.Fatalf("peer spark after refused changes = %+v, %v, want its address unchanged", got, err)
	}
	if _, err := store.Peer(profile, "dusk"); err == nil {
		t.Fatal("a refused /peers add saved the peer")
	}
}
