package server

import (
	"context"
	"path/filepath"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/server/servertest"
	"github.com/nickheyer/icebath/v2/internal/shellpath"
	shellpathv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/shellpath/v1"
)

// settings returns the settings of a folder of the test's own, with the home and cache folders inside it, so nothing the service looks at
// or writes is the computer's own.
func settings(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	return config.New(dir)
}

// TestSettingUpTheShellPathRefusesAConnectionHeldToOneProfile verifies that a connection held to one profile cannot have the server edit
// its computer's shell startup files, which belong to every profile, before anything is looked at.
func TestSettingUpTheShellPathRefusesAConnectionHeldToOneProfile(t *testing.T) {
	cfg := settings(t)
	// No shell path is given, so a call that gets as far as editing files panics and fails the test.
	svc := &service{}
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if _, err := svc.SetUp(ctx, &shellpathv1.SetUpRequest{}); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("SetUp from a connection held to one profile = %v, want PermissionDenied", err)
		}
	})
}

// TestSettingUpTheShellPathAdmitsAClientForEveryProfileElsewhere verifies that a client connected for every profile with the server's
// password, which carries no ticket and need not run on the server's computer, may set the shell path up, as the owner's Shell commands
// page offers it, and that the report tells such a client it is not on that computer while a local program with a ticket is told it is.
func TestSettingUpTheShellPathAdmitsAClientForEveryProfileElsewhere(t *testing.T) {
	cfg := settings(t)
	svc := &service{shells: shellpath.New(cfg, nil)}
	// No file is named, so setting up writes nothing whatever it finds.
	if _, err := svc.SetUp(context.Background(), &shellpathv1.SetUpRequest{}); connect.CodeOf(err) == connect.CodePermissionDenied {
		t.Fatalf("SetUp from a client connected for every profile = %v, want it admitted", err)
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
