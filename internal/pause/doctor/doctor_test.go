package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/pause"
	pauseconfig "github.com/lotekrelay/icebath/v2/internal/pause/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestDoctorFixLiftsTheEmergencyStopOnlyForWhoeverUnpauseLetsLiftIt verifies that the repair /doctor fix and DoctorService.Run offer
// for an emergency stop lifts it for whoever /unpause and PauseService.Unpause let lift it, and leaves it in force for everyone they keep
// it from: a sender who may not lower a protection (tools.GuardOf), a chat sender while the profile keeps the stop from chat apps, and a
// client the server holds to CanLower without it (server.Demand); while a chat sender lifts it where chat apps may, and the person at
// an icebath window lifts it.
func TestDoctorFixLiftsTheEmergencyStopOnlyForWhoeverUnpauseLetsLiftIt(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	stops := pause.New(cfg)
	checks := doctor.New(cfg)
	Register(checks, stops)
	ticketed := servertest.Ticketed(t, cfg)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	settings := cfg.In("default")
	ctx := context.Background()
	if _, _, _, err := stops.Engage(ctx, "", "you in your icebath client", "an incident"); err != nil {
		t.Fatal(err)
	}
	// fix runs /doctor fix for the emergency stop's check as ctx's caller and returns what its repair said.
	fix := func(ctx context.Context) doctor.Repaired {
		t.Helper()
		var repairs []doctor.Repaired
		if _, err := checks.Run(ctx, settings, doctor.Ask{Only: []string{"pause.stop"}, Repair: true}, func(result doctor.Result) {
			repairs = append(repairs, result.Repairs...)
		}); err != nil {
			t.Fatal(err)
		}
		if len(repairs) != 1 {
			t.Fatalf("/doctor fix ran %d repairs for the emergency stop, want 1", len(repairs))
		}
		return repairs[0]
	}
	held := func(who string) {
		t.Helper()
		if _, paused := stops.Paused("default"); !paused {
			t.Fatalf("/doctor fix from %s lifted the emergency stop", who)
		}
	}
	const shared = "This session answers everyone in this chat, so a protection cannot be turned off for all of them from here."
	chat := tools.WithAuthor(ctx, tools.Author{ID: "user-a", Name: "User A"})
	if err := settings.Set(pauseconfig.Chats, true); err != nil {
		t.Fatal(err)
	}
	if got := fix(tools.WithGuard(chat, shared)); got.Err == nil || !strings.Contains(got.Err.Error(), shared) {
		t.Errorf("/doctor fix from a chat sender in a shared chat = %+v, want it refused with the guard", got)
	}
	held("a chat sender in a shared chat")
	if got := fix(tools.WithGuard(ctx, "icebath cannot verify that you started this client.")); got.Err == nil ||
		!strings.Contains(got.Err.Error(), "icebath cannot verify") {
		t.Errorf("/doctor fix from a client icebath cannot verify = %+v, want it refused with the guard", got)
	}
	held("a client icebath cannot verify")
	if err := settings.Set(pauseconfig.Chats, false); err != nil {
		t.Fatal(err)
	}
	if got := fix(chat); got.Err == nil || !strings.Contains(got.Err.Error(), "cannot be used from chat in this profile") {
		t.Errorf("/doctor fix from a chat sender where chat apps may not use the stop = %+v, want it refused", got)
	}
	held("a chat sender where chat apps may not use the stop")
	ticketed("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if got := fix(ctx); connect.CodeOf(got.Err) != connect.CodePermissionDenied || !strings.Contains(got.Err.Error(), "does not allow") {
			t.Errorf("DoctorService.Run repairing through a ticket without CanLower = %+v, want PermissionDenied", got)
		}
	})
	held("a ticket without CanLower")
	if err := settings.Set(pauseconfig.Chats, true); err != nil {
		t.Fatal(err)
	}
	if got := fix(chat); got.Err != nil {
		t.Errorf("/doctor fix from a chat sender where chat apps may use the stop = %+v, want the stop lifted", got)
	}
	if _, paused := stops.Paused("default"); paused {
		t.Fatal("/doctor fix from a chat sender where chat apps may use the stop left the emergency stop in force")
	}
	if _, _, _, err := stops.Engage(ctx, "", "you in your icebath client", "an incident"); err != nil {
		t.Fatal(err)
	}
	if got := fix(ctx); got.Err != nil {
		t.Errorf("/doctor fix at an icebath window = %+v, want the stop lifted", got)
	}
	if _, paused := stops.Paused("default"); paused {
		t.Fatal("/doctor fix at an icebath window left the emergency stop in force")
	}
}
