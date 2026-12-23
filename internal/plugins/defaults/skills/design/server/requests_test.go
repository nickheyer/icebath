package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	designconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	designv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/design/v1"
)

// designed returns DesignService over a fresh settings folder whose default profile is active.
func designed(t *testing.T) (*service, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	skillsconfig.Register(cfg, func(*config.Config) []config.Option { return nil }, func() []config.Option { return nil })
	designconfig.Register(cfg)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	tm := terminal.New(cfg, nil)
	t.Cleanup(func() {
		tm.Close()
		cfg.Close()
	})
	p := packs.New(tm, packages.New(cfg), &skills.Registry{})
	return &service{config: cfg, packs: p, verbs: &Verbs{config: cfg, packs: p}}, cfg
}

// TestCommandSentAgainTurnsThePackOnOnce verifies that DesignService.Command sent again with the request ID of an earlier request answers
// as that request did without turning the pack on again, and turns it on again under another request ID or none.
func TestCommandSentAgainTurnsThePackOnOnce(t *testing.T) {
	svc, cfg := designed(t)
	egm, ok := packs.Find("egm")
	if !ok {
		t.Fatal("no design pack is called egm")
	}
	on := func() bool { return cfg.GetBool(egm.Key) }
	off := func() {
		if err := cfg.Set(egm.Key, false); err != nil {
			t.Fatal(err)
		}
	}
	command := func(id string) (*designv1.CommandResponse, error) {
		return svc.Command(context.Background(), &designv1.CommandRequest{Line: "/design on egm", RequestId: id})
	}
	off()
	first, err := command("request-a")
	if err != nil || !on() {
		t.Fatalf("the first command = %v, %v, want the pack turned on", first, err)
	}
	off()
	again, err := command("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("the command sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
	}
	if on() {
		t.Fatal("the command sent again with its request ID turned the pack on again")
	}
	for _, id := range []string{"request-b", ""} {
		if _, err := command(id); err != nil || !on() {
			t.Fatalf("the command with request ID %q = %v, want the pack turned on again", id, err)
		}
		off()
	}
}

// TestEngineSentAgainAnswersAsTheFirst verifies that DesignService.Engine sent again with the request ID of an earlier request gets that
// request's answer without looking for the engine again, also after the engine folder changed, and that another request ID, or none,
// looks again and answers for the folder set now.
func TestEngineSentAgainAnswersAsTheFirst(t *testing.T) {
	svc, cfg := designed(t)
	engine := func(id string) (*designv1.EngineResponse, error) {
		return svc.Engine(context.Background(), &designv1.EngineRequest{RequestId: id})
	}
	first, err := engine("request-a")
	if err != nil || first.GetEngine().GetCache() == "" {
		t.Fatalf("the first engine request = %v, %v, want where the engine is kept", first, err)
	}
	folder := filepath.Join(t.TempDir(), "engines")
	if err := cfg.Set(designconfig.ImpeccableHome, folder); err != nil {
		t.Fatal(err)
	}
	again, err := engine("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("the engine request sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
	}
	for _, id := range []string{"request-b", ""} {
		other, err := engine(id)
		if err != nil || other.GetEngine().GetCache() == first.GetEngine().GetCache() {
			t.Errorf("the engine request with request ID %q = %v, %v, want it looked for in %s", id, other, err, folder)
		}
	}
}
