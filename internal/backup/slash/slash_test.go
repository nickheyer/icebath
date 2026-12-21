package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/backup"
	backupserver "github.com/nickheyer/icebath/v2/internal/backup/server"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/server/servertest"
	"github.com/nickheyer/icebath/v2/internal/slash"
)

// profiles is the profile store of the settings folder under test.
type profiles struct{ cfg *config.Config }

func (p profiles) Names() ([]string, error) { return p.cfg.Profiles(), nil }
func (p profiles) Exists(name string) bool  { return p.cfg.Exists(name) }
func (p profiles) Hold(_ []string, _ string, _ bool, work func() error) (int, error) {
	return 0, work()
}

// TestBackupCommandsHoldAChatAndAConnectionHeldToOneProfile verifies that /backup and /snapshot, as a session runs them, tell a chat
// app from icebath's own clients and the command line: from a chat, restoring, removing, pruning, mending and writing an archive to a
// chosen path are refused before anything is looked up or written, while icebath's own clients and the command line go on to the
// archive they name; and that a connection held to one profile uses neither command, as BackupService refuses it.
func TestBackupCommandsHoldAChatAndAConnectionHeldToOneProfile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	bk := backup.New(cfg, profiles{cfg: cfg}, nil)
	c := commands{verbs: backupserver.Register(&server.Server{}, cfg, bk)}
	ticketed := servertest.Ticketed(t, cfg)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	run := func(ctx context.Context, command, platform, argument string) error {
		_, err := c.run(command)(ctx, &slash.Call{Platform: platform, Argument: argument, Config: cfg})
		return err
	}
	const chat = "not from a chat app"
	archive := filepath.Join(dir, "chat.zip")
	for _, line := range []string{"restore 1", "remove 1", "prune 1", "mend", "create --to " + archive} {
		if err := run(context.Background(), backupserver.Command, "telegram", line); err == nil || !strings.Contains(err.Error(), chat) {
			t.Errorf("/backup %s from a chat = %v, want it refused", line, err)
		}
	}
	for _, line := range []string{"restore 1", "remove 1"} {
		if err := run(context.Background(), backupserver.SnapshotCommand, "telegram", line); err == nil || !strings.Contains(err.Error(), chat) {
			t.Errorf("/snapshot %s from a chat = %v, want it refused", line, err)
		}
	}
	if _, err := os.Stat(archive); !os.IsNotExist(err) {
		t.Errorf("a refused /backup create --to still wrote the archive: %v", err)
	}
	// icebath's own clients and the command line go on to look for the archive or snapshot named, which does not exist.
	for _, platform := range []string{"tui", "cli", "desktop"} {
		for _, line := range []string{"restore 1", "remove 1"} {
			for _, command := range []string{backupserver.Command, backupserver.SnapshotCommand} {
				if err := run(context.Background(), command, platform, line); err == nil || strings.Contains(err.Error(), chat) {
					t.Errorf("/%s %s from %s = %v, want it to go on to the archive it names", command, line, platform, err)
				}
			}
		}
		if err := run(context.Background(), backupserver.Command, platform, "list"); err != nil {
			t.Errorf("/backup list from %s = %v", platform, err)
		}
	}
	// The check runs on the test server's request goroutine, so it reports with Errorf, never Fatal.
	ticketed("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		for _, command := range []string{backupserver.Command, backupserver.SnapshotCommand} {
			if err := run(ctx, command, "tui", "list"); err == nil || !strings.Contains(err.Error(), "held to one profile") {
				t.Errorf("/%s list for a connection held to one profile = %v, want it refused", command, err)
			}
		}
	})
}
