package update_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/update"
	updateserver "github.com/lotekrelay/icebath/v2/internal/update/server"
	updatev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/update/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/update/v1/updatev1connect"
)

// TestAWatchOpensWithWhatStands verifies UpdateService.Watch through the server: a stream opened before any check first says "none"
// with what the last check found, the offer a check found before a stream opened is that stream's first message, a newer version a later
// check finds follows on the open stream, and a mine stream with no notice of another process opens with "none".
func TestAWatchOpensWithWhatStands(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, "cache")
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("LOCALAPPDATA", cache)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "settings"))
	t.Cleanup(func() { cfg.Close() })
	up := update.New(cfg, nil, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	srv := server.New(cfg)
	updateserver.Register(srv, cfg, up)
	c := updatev1connect.NewUpdateServiceClient(client.InProcess(srv.Services, client.NewIdentity("default")))
	open := func(mine bool) (updatev1connect.UpdateServiceWatchClientStream, *updatev1.WatchResponse) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		t.Cleanup(cancel)
		stream, err := c.Watch(ctx, &updatev1.WatchRequest{Mine: mine})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { stream.Close() })
		first, err := stream.Receive()
		if err != nil {
			t.Fatal(err)
		}
		return stream, first
	}

	if _, first := open(false); first.GetKind() != update.None || first.GetText() != (update.Offer{}).Said() {
		t.Fatalf("first message before any check = %v, want none saying %q", first, (update.Offer{}).Said())
	}

	running := install.Running()
	offer := update.Offer{Checked: time.Now().Truncate(time.Second), Build: running.Version, Commit: running.Commit, Channel: "stable",
		Version: "99.0.0", Moves: true}
	data, err := json.Marshal(offer)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(update.Shared(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(update.Shared(), "check.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	stream, first := open(false)
	if first.GetKind() != update.Offered || first.GetVersion() != "99.0.0" || !first.GetAt().AsTime().Equal(offer.Checked) {
		t.Fatalf("first message after a check found 99.0.0 = %v, want the standing offer at the time of the check", first)
	}

	later := update.Offer{Checked: time.Now(), Build: running.Version, Commit: running.Commit, Channel: "stable", Version: "99.1.0",
		Moves: true}
	up.Announce(offer, true, later)
	next, err := stream.Receive()
	if err != nil || next.GetKind() != update.Offered || next.GetVersion() != "99.1.0" {
		t.Fatalf("message after a later check found 99.1.0 = %v, %v, want that offer", next, err)
	}

	if _, first := open(true); first.GetKind() != update.None {
		t.Fatalf("first message of a mine stream with no notice of another process = %v, want none", first)
	}
}
