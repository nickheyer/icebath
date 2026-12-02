package delegation

import (
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
)

// Methods of the tests: one that runs, and one whose plugin says it can't
type methods struct{}

func (methods) Backends() []Backend {
	return []Backend{{Name: "swift", Title: "Swift"}, {Name: "stuck", Title: "Stuck", Available: func(*config.Config) bool { return false }}}
}

// A method written as a reference to a variable is judged by the method the variable names, and a refusal names the reference rather than
// the variable's value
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
		t.Fatalf("a method the variable names that runs is refused: %v", err)
	}
	t.Setenv("ICEBATH_TEST_METHOD", "stuck")
	err := d.checkMethod(cfg, delegationconfig.Backend, "${ICEBATH_TEST_METHOD}")
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_METHOD}") || strings.Contains(err.Error(), "stuck") {
		t.Fatalf("a method that can't run is refused as %v", err)
	}
	// The method the settings select is refused the same way
	if err := cfg.Set(delegationconfig.Backend, "${ICEBATH_TEST_METHOD}"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Active(cfg); err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_METHOD}") ||
		strings.Contains(err.Error(), "stuck") {
		t.Fatalf("the method of the settings is refused as %v", err)
	}
}
