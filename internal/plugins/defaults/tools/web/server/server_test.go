package server

import (
	"context"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
	webv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/web/v1"
)

// acme is a test backend supporting both search and extract.
type acme struct{}

func (acme) Backends(*config.Config) []web.Backend {
	return []web.Backend{{Name: "acme", Title: "Acme",
		Search:  func(context.Context, *config.Config, string, int) (*web.Results, error) { return nil, nil },
		Extract: func(context.Context, *config.Config, []string, string) ([]*web.Page, error) { return nil, nil }}}
}

// Verify that choose() resolves ${VAR} references while keeping the unexpanded placeholder in config.
func TestAChoiceKeepsItsReference(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: webconfig.Key, Title: "Web search", Settings: []config.Setting{
		{Key: webconfig.Backend, Title: "Service", Default: ""},
		{Key: webconfig.SearchBackend, Title: "Searches", Default: ""},
		{Key: webconfig.ExtractBackend, Title: "Pages", Default: ""},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	backends := &web.Registry{}
	backends.Register(acme{})
	t.Setenv("ICEBATH_TEST_WEB", "acme")
	if done, err := choose(cfg, backends, webconfig.Backend, web.Both, "${ICEBATH_TEST_WEB}"); !done || err != nil {
		t.Fatalf("choose() = (%v, %v), want (true, nil)", done, err)
	}
	if cfg.Written(webconfig.Backend) != "${ICEBATH_TEST_WEB}" || cfg.GetString(webconfig.Backend) != "acme" {
		t.Fatalf("Written=%v, GetString=%v; want ${ICEBATH_TEST_WEB} and acme", cfg.Written(webconfig.Backend), cfg.GetString(webconfig.Backend))
	}
	// Verify that an unknown expanded backend name is rejected.
	t.Setenv("ICEBATH_TEST_WEB", "nobody")
	if done, err := choose(cfg, backends, webconfig.Backend, web.Both, "${ICEBATH_TEST_WEB}"); !done || err == nil {
		t.Fatal("choose() succeeded for unknown backend, want error")
	}
}

// TestProtoUsesChooseTheirCapabilities verifies the capability each proto Use value chooses, with an unspecified Use keeping the
// current one.
func TestProtoUsesChooseTheirCapabilities(t *testing.T) {
	for use, want := range map[webv1.Use]web.Use{webv1.Use_USE_BOTH: web.Both, webv1.Use_USE_SEARCH: web.Searches,
		webv1.Use_USE_PAGES: web.Pages, webv1.Use_USE_UNSPECIFIED: web.Unchanged} {
		if got := uses(use); got != want {
			t.Errorf("uses(%v) = %v, want %v", use, got, want)
		}
	}
}
