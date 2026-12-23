package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	designconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	designv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/design/v1"
)

// errWent marks a request that got past every check to the packs.
var errWent = errors.New("went on to the packs")

// TestTurningADesignPackOnIsKeptToTheUser verifies that what turns a design pack on, /design on, /hallmark-install and DesignService.Pack
// and Command, is refused to a sender who may not lower a protection (tools.GuardOf) and held to CanLower for a client (server.Demand)
// before anything is written, that DesignService.Command keeps the refusal's own code, and that turning a pack off and a dry install
// are not held.
func TestTurningADesignPackOnIsKeptToTheUser(t *testing.T) {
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
	// No packs are given, so a request that gets past the checks to them panics, which counts as going on.
	v := &Verbs{config: cfg}
	svc := &service{config: cfg, verbs: v}
	from := From{Profile: "default"}
	went := func(do func() error) (err error) {
		defer func() {
			if recover() != nil {
				err = errWent
			}
		}()
		return do()
	}
	const unproven = "icebath cannot verify that you started this client."
	guarded := tools.WithGuard(context.Background(), unproven)
	if said, err := v.Run(guarded, from, "on hallmark"); err == nil || !strings.Contains(err.Error(), unproven) {
		t.Errorf("/design on from a guarded sender = %q, %v, want it refused", said, err)
	}
	if said, err := v.Install(guarded, from, ""); err == nil || !strings.Contains(err.Error(), unproven) {
		t.Errorf("/hallmark-install from a guarded sender = %q, %v, want it refused", said, err)
	}
	if err := went(func() error { _, err := v.Install(guarded, from, "--dry-run"); return err }); !errors.Is(err, errWent) {
		t.Errorf("/hallmark-install --dry-run from a guarded sender = %v, want it to go on", err)
	}
	if said, err := v.Run(guarded, from, "off hallmark"); err != nil {
		t.Errorf("/design off from a guarded sender = %q, %v, want it allowed", said, err)
	}
	held := func(err error) bool {
		return connect.CodeOf(err) == connect.CodePermissionDenied && strings.Contains(err.Error(), "does not allow")
	}
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if said, err := v.Run(ctx, from, "on hallmark"); !held(err) {
			t.Errorf("/design on through a ticket without CanLower = %q, %v, want PermissionDenied", said, err)
		}
		if said, err := v.Install(ctx, from, ""); !held(err) {
			t.Errorf("/hallmark-install through a ticket without CanLower = %q, %v, want PermissionDenied", said, err)
		}
		if _, err := svc.Pack(ctx, &designv1.PackRequest{Profile: "default", Name: "hallmark", On: true}); !held(err) {
			t.Errorf("DesignService.Pack on through a ticket without CanLower = %v, want PermissionDenied", err)
		}
		if _, err := svc.Command(ctx, &designv1.CommandRequest{Profile: "default", Line: "/design on hallmark"}); !held(err) ||
			!strings.HasPrefix(err.Error(), "permission_denied: This connection's") {
			t.Errorf("DesignService.Command /design on through a ticket without CanLower = %v, want PermissionDenied", err)
		}
		if _, err := svc.Pack(ctx, &designv1.PackRequest{Profile: "default", Name: "hallmark"}); err != nil {
			t.Errorf("DesignService.Pack off through a ticket without CanLower = %v, want it allowed", err)
		}
	})
	if cfg.In("default").GetBool(designconfig.Hallmark) {
		t.Fatal("a refused request turned Hallmark on")
	}
}
