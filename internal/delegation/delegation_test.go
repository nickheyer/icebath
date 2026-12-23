package delegation

import (
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	delegationconfig "github.com/lotekrelay/icebath/v2/internal/delegation/config"
)

// methods registers an available test backend and an unavailable test backend.
type methods struct{}

func (methods) Backends() []Backend {
	return []Backend{{Name: "swift", Title: "Swift"}, {Name: "stuck", Title: "Stuck", Available: func(*config.Config) bool { return false }}}
}

// TestAMethodIsJudgedAsReadAndNamedAsWritten verifies env var references are evaluated on expanded values while errors display the unexpanded reference.
func TestAMethodIsJudgedAsReadAndNamedAsWritten(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: delegationconfig.Key, Title: "Subagents", Settings: []config.Setting{
		{Key: delegationconfig.Backend, Title: "Method", Default: ""},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	d := &Delegation{}
	d.Register(methods{})
	t.Setenv("ICEBATH_TEST_METHOD", "swift")
	if err := d.checkMethod(cfg, delegationconfig.Backend, "${ICEBATH_TEST_METHOD}"); err != nil {
		t.Fatalf("unexpected error for available env-referenced method: %v", err)
	}
	t.Setenv("ICEBATH_TEST_METHOD", "stuck")
	err := d.checkMethod(cfg, delegationconfig.Backend, "${ICEBATH_TEST_METHOD}")
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_METHOD}") || strings.Contains(err.Error(), "stuck") {
		t.Fatalf("unavailable env-referenced method error = %v", err)
	}
	// Active must preserve the unexpanded reference the same way.
	if err := cfg.Set(delegationconfig.Backend, "${ICEBATH_TEST_METHOD}"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Active(cfg); err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_METHOD}") ||
		strings.Contains(err.Error(), "stuck") {
		t.Fatalf("Active error for unavailable env-referenced method = %v", err)
	}
}
