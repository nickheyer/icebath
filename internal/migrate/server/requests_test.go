package server

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	migratev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/migrate/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/migrate/v1/migratev1connect"
)

// TestCleanAnswersARepeatOnce verifies that moving another app's folder aside sent again with the same request ID gets the first answer
// and moves nothing twice, and that another request ID, and none, move it again.
func TestCleanAnswersARepeatOnce(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	t.Cleanup(func() { cfg.Close() })
	mg := migrate.New(cfg, nil, nil)
	folder := filepath.Join(dir, ".tidy")
	var moves atomic.Int32
	mg.Register(migrate.Sources{{
		Name:  "tidy",
		Title: "Tidy app",
		Find:  func(*config.Config) []migrate.Place { return []migrate.Place{{Path: folder, Label: "home"}} },
		Read: func(context.Context, *config.Config, migrate.Place, migrate.Ask) (migrate.Setup, error) {
			return migrate.Setup{}, nil
		},
		Clean: func(_ context.Context, place migrate.Place, dry bool) (migrate.Cleaned, error) {
			if !dry {
				moves.Add(1)
			}
			return migrate.Cleaned{To: place.Path + ".moved", Held: []string{"config.json"}}, nil
		},
	}})
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	// A client in this process is on the computer that runs icebath.
	services := connect.NewServer()
	migratev1connect.RegisterMigrateServiceHandler(services, &service{config: cfg, migrate: mg})
	c := migratev1connect.NewMigrateServiceClient(connect.NewClient(connectinprocess.New(services)))
	clean := func(id string) (*migratev1.CleanResponse, error) {
		return c.Clean(t.Context(), &migratev1.CleanRequest{Profile: "default", Source: "tidy", Place: folder, Anyway: true, RequestId: id})
	}
	first, err := clean("request-a")
	if err != nil || moves.Load() != 1 {
		t.Fatalf("Clean = %v, %v after %d moves, want one move", first, err, moves.Load())
	}
	if again, err := clean("request-a"); err != nil || !proto.Equal(first, again) || moves.Load() != 1 {
		t.Errorf("Clean sent again with its request ID = %v, %v after %d moves, want the first answer and no other move", again, err,
			moves.Load())
	}
	for i, id := range []string{"request-b", ""} {
		if _, err := clean(id); err != nil || moves.Load() != int32(2+i) {
			t.Errorf("Clean with request ID %q = %v after %d moves, want it to move the folder again", id, err, moves.Load())
		}
	}
}
