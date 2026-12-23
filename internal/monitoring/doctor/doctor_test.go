package doctor

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	monitoringconfig "github.com/lotekrelay/icebath/v2/internal/monitoring/config"
)

func TestScrapeDoctorAllowsLocalAccessWithoutToken(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(monitoringconfig.TokenVariable, "")
	cfg := config.New(dir)
	mo := monitoring.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Set(monitoringconfig.Scrape, true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(monitoringconfig.Access, monitoringconfig.Local); err != nil {
		t.Fatal(err)
	}

	findings, err := (checks{monitoring: mo}).scrape(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].Status != doctor.Good {
		t.Fatalf("scrape findings = %+v, want 1 Good finding", findings)
	}
}
