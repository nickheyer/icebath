package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	profilev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
)

// TestAWindowBackAfterARenameIsToldTheNewName verifies that Attend for a profile renamed while the window was away holds the window on
// the new name and says the rename as its first message, and that a profile that exists is never taken for a rename.
func TestAWindowBackAfterARenameIsToldTheNewName(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	pr := profile.New(cfg)
	t.Cleanup(func() { _ = pr.Close() })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{profile.Default, "work"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	if _, err := pr.Rename("work", "job", profile.Asking{}); err != nil {
		t.Fatal(err)
	}
	if got := pr.RenamedTo("work"); got != "job" {
		t.Fatalf("RenamedTo(work) = %q, want job", got)
	}
	if got := pr.RenamedTo("job"); got != "" {
		t.Fatalf("RenamedTo(job) of a profile that exists = %q, want none", got)
	}

	host := server.New(cfg)
	Register(host, pr, nil)
	pc := profilev1connect.NewProfileServiceClient(client.InProcess(host.Services, nil))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	stream, err := pc.Attend(ctx, &profilev1.AttendRequest{Profile: "work"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if first.GetRenamed() != "job" {
		t.Fatalf("first message for a window back on the old name = %v, want the rename to job", first)
	}
}
