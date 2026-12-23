package server

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	installv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/install/v1"
)

// TestTheReportSaysAClientWithATicketOfThisComputerIsHere verifies that Report says here to a local ticketed client, not a password one.
func TestTheReportSaysAClientWithATicketOfThisComputerIsHere(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("LOCALAPPDATA", filepath.Join(dir, "local"))
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "settings"))
	t.Cleanup(func() { cfg.Close() })
	ticketed := servertest.Ticketed(t, cfg)
	// servertest serves the settings folder with a server of its own, so the run the report names is a server of another folder.
	other := config.New(filepath.Join(dir, "other"))
	t.Cleanup(func() { other.Close() })
	host := server.New(other)
	t.Cleanup(func() { host.Close() })
	svc := &service{host: host, daemon: install.NewDaemon(cfg.Dir()), config: cfg}
	report, err := svc.Report(context.Background(), &installv1.ReportRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if report.GetHere() {
		t.Error("Report to a password client says it runs on the server's computer")
	}
	// The check runs on the test server's request goroutine, so it reports with Errorf, never Fatal.
	ticketed("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		report, err := svc.Report(ctx, &installv1.ReportRequest{})
		switch {
		case err != nil:
			t.Errorf("Report to a local program with a ticket = %v", err)
		case !report.GetHere():
			t.Error("Report to a local program with a ticket from the control channel says it runs on another computer")
		}
	})
}
