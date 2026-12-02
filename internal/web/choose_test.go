package web

import (
	"context"
	"reflect"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
)

// A service that searches and reads pages
type acme struct{}

func (acme) Backends(*config.Config) []Backend {
	return []Backend{{Name: "acme", Title: "Acme",
		Search:  func(context.Context, *config.Config, string, int) (*Results, error) { return nil, nil },
		Extract: func(context.Context, *config.Config, []string, string) ([]*Page, error) { return nil, nil }}}
}

// Choosing a plan for one service writes the plans of the others back as the settings write them, every reference kept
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
		t.Fatalf("the plans are written as %v", got)
	}
}
