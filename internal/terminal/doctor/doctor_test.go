package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// shelf offers this computer and, while boxed, a container, as an extension that is later removed would.
type shelf struct {
	mu    sync.Mutex
	boxed bool
}

func (s *shelf) Backends() []terminal.Backend {
	s.mu.Lock()
	defer s.mu.Unlock()
	backends := []terminal.Backend{{Name: "local", Title: "This computer"}}
	if s.boxed {
		backends = append(backends, terminal.Backend{Name: "box", Title: "Box", Container: true, Home: "/root/.icebath"})
	}
	return backends
}

// TestDoctorFixMakesCommandsRunHereOnlyForWhoeverMaySwitchWhereTheyRun verifies that the repair /doctor fix and DoctorService.Run offer
// when the configured command environment is gone, which makes commands run on this computer, is refused to everyone /sandbox and
// BackendService.Use refuse a switch: a chat sender, a sender who may not lower a protection (tools.GuardOf), and a client the server holds
// to CanLower without it (server.Demand); while the person at an icebath window makes it.
func TestDoctorFixMakesCommandsRunHereOnlyForWhoeverMaySwitchWhereTheyRun(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("TERMINAL_ENV", "")
	os.Unsetenv("TERMINAL_ENV")
	cfg := config.New(dir)
	host := terminal.New(cfg, hooks.New(cfg))
	offered := &shelf{boxed: true}
	host.Register(offered)
	checks := doctor.New(cfg)
	Register(checks, host)
	ticketed := servertest.Ticketed(t, cfg)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	settings := cfg.In("default")
	if err := settings.Set(terminalconfig.Backend, "box"); err != nil {
		t.Fatal(err)
	}
	offered.mu.Lock()
	offered.boxed = false
	offered.mu.Unlock()
	fix := func(ctx context.Context) doctor.Repaired {
		t.Helper()
		var repairs []doctor.Repaired
		if _, err := checks.Run(ctx, settings, doctor.Ask{Only: []string{"terminal.place"}, Repair: true}, func(result doctor.Result) {
			repairs = append(repairs, result.Repairs...)
		}); err != nil {
			t.Fatal(err)
		}
		if len(repairs) != 1 {
			t.Fatalf("/doctor fix ran %d repairs for where commands run, want 1", len(repairs))
		}
		return repairs[0]
	}
	kept := func(who string) {
		t.Helper()
		if got := settings.GetString(terminalconfig.Backend); got != "box" {
			t.Fatalf("/doctor fix from %s switched where commands run to %q", who, got)
		}
	}
	ctx := context.Background()
	const shared = "This session answers everyone in this chat, so a protection cannot be turned off for all of them from here."
	chat := tools.WithAuthor(ctx, tools.Author{ID: "user-a", Name: "User A"})
	if got := fix(chat); got.Err == nil || !strings.Contains(got.Err.Error(), "Only one of icebath's own clients can switch where commands run") {
		t.Errorf("/doctor fix from a chat sender = %+v, want it refused", got)
	}
	kept("a chat sender")
	if got := fix(tools.WithGuard(chat, shared)); got.Err == nil {
		t.Errorf("/doctor fix from a chat sender in a shared chat = %+v, want it refused", got)
	}
	kept("a chat sender in a shared chat")
	const unproven = "icebath cannot verify that you started this client."
	if got := fix(tools.WithGuard(ctx, unproven)); got.Err == nil || !strings.Contains(got.Err.Error(), unproven) {
		t.Errorf("/doctor fix from a client icebath cannot verify = %+v, want it refused with the guard", got)
	}
	kept("a client icebath cannot verify")
	ticketed("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if got := fix(ctx); connect.CodeOf(got.Err) != connect.CodePermissionDenied || !strings.Contains(got.Err.Error(), "does not allow") {
			t.Errorf("DoctorService.Run repairing through a ticket without CanLower = %+v, want PermissionDenied", got)
		}
	})
	kept("a ticket without CanLower")
	if got := fix(ctx); got.Err != nil {
		t.Fatalf("/doctor fix at an icebath window = %+v, want commands to run here", got)
	}
	if got := settings.GetString(terminalconfig.Backend); got != "local" {
		t.Fatalf("/doctor fix at an icebath window left where commands run at %q, want local", got)
	}
}
