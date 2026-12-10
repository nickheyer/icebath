package server

import (
	"context"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/web"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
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
