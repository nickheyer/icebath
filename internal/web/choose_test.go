package web

import (
	"context"
	"reflect"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

// acme is a test backend supporting both search and page extraction.
type acme struct{}

func (acme) Backends(*config.Config) []Backend {
	return []Backend{{Name: "acme", Title: "Acme",
		Search:  func(context.Context, *config.Config, string, int) (*Results, error) { return nil, nil },
		Extract: func(context.Context, *config.Config, []string, string) ([]*Page, error) { return nil, nil }}}
}

// Choosing a plan for one service preserves other services' written plans and variable references.
func TestAPlanKeepsTheOthersAsWritten(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: webconfig.Key, Title: "Web search", Settings: []config.Setting{
		{Key: webconfig.Backend, Title: "Service", Default: ""},
		{Key: webconfig.SearchBackend, Title: "Searches", Default: ""},
		{Key: webconfig.ExtractBackend, Title: "Pages", Default: ""},
		{Key: webconfig.ProviderTier, Title: "Plans", Default: map[string]any{}},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_PLAN", webconfig.Free)
	if err := cfg.Set(webconfig.ProviderTier, map[string]any{"other": "${ICEBATH_TEST_PLAN}"}); err != nil {
		t.Fatal(err)
	}
	backends := &Registry{}
	backends.Register(acme{})
	if _, err := backends.Choose(cfg, "acme", Unchanged, webconfig.Paid); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"other": "${ICEBATH_TEST_PLAN}", "acme": webconfig.Paid}
	if got := cfg.Written(webconfig.ProviderTier); !reflect.DeepEqual(got, want) {
		t.Fatalf("written provider tiers = %v, want %v", got, want)
	}
}
