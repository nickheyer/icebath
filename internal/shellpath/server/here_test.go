package server

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/shellpath"
	shellpathv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/shellpath/v1"
)

// settings returns the settings in a temporary folder, with the home and cache folders inside it, so the service never reads or writes
// the computer's own files.
func settings(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("LOCALAPPDATA", filepath.Join(dir, "local"))
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

// TestSettingUpTheShellPathRefusesAConnectionHeldToOneProfile verifies that a connection held to one profile cannot have the server edit
// its computer's shell startup files, which belong to every profile, before anything is looked at.
func TestSettingUpTheShellPathRefusesAConnectionHeldToOneProfile(t *testing.T) {
	cfg := settings(t)
	// The service has no shell path at all, so only a refusal before anything is looked at passes.
	svc := &service{}
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		_, err := svc.SetUp(ctx, &shellpathv1.SetUpRequest{})
		refused, ok := errors.AsType[*connect.Error](err)
		switch {
		case !ok || refused.Code() != connect.CodePermissionDenied:
			t.Errorf("SetUp from a connection held to one profile = %v, want PermissionDenied", err)
		case refused.Message() != shellpath.ErrScoped.Error():
			t.Errorf("SetUp refused a connection held to one profile with %q, want %q", refused.Message(), shellpath.ErrScoped.Error())
		}
	})
}

// TestSettingUpTheShellPathAdmitsAClientForEveryProfileElsewhere verifies that a client connected for every profile with the server's
// password, without a ticket and maybe on another computer, may set the shell path up, and that the report says such a client is
// elsewhere while it says a local program with a ticket is on the server's computer.
func TestSettingUpTheShellPathAdmitsAClientForEveryProfileElsewhere(t *testing.T) {
	cfg := settings(t)
	sh := shellpath.New(cfg, nil)
	t.Cleanup(func() { sh.Close() })
	svc := &service{shells: sh}
	// No file is named, so setting up writes nothing whatever it finds.
	response, err := svc.SetUp(context.Background(), &shellpathv1.SetUpRequest{})
	if err != nil {
		t.Fatalf("SetUp from a client connected for every profile = %v, want it admitted", err)
	}
	if len(response.GetLines()) == 0 {
		t.Error("SetUp without files answered with no line, want a line saying nothing changed")
	}
	report, err := svc.Report(context.Background(), &shellpathv1.ReportRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if report.GetHere() {
		t.Error("Report to a password client says it runs on the server's computer")
	}
	// The check runs on the test server's request goroutine, so it reports with Errorf, never Fatal.
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		report, err := svc.Report(ctx, &shellpathv1.ReportRequest{})
		switch {
		case err != nil:
			t.Errorf("Report to a local program with a ticket = %v", err)
		case !report.GetHere():
			t.Error("Report to a local program with a ticket from the control channel says it runs elsewhere")
		}
	})
}
