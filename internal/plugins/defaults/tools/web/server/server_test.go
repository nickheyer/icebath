package server

import (
	"context"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/web"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
)

// A service that searches and reads pages
type acme struct{}

func (acme) Backends(*config.Config) []web.Backend {
	return []web.Backend{{Name: "acme", Title: "Acme",
		Search:  func(context.Context, *config.Config, string, int) (*web.Results, error) { return nil, nil },
		Extract: func(context.Context, *config.Config, []string, string) ([]*web.Page, error) { return nil, nil }}}
}

// A choice of service written as a reference to a variable chooses the service the variable names, and is kept as it is written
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
		t.Fatalf("the choice was made %v: %v", done, err)
	}
	if cfg.Written(webconfig.Backend) != "${ICEBATH_TEST_WEB}" || cfg.GetString(webconfig.Backend) != "acme" {
		t.Fatalf("the choice is kept as %v and read as %v", cfg.Written(webconfig.Backend), cfg.GetString(webconfig.Backend))
	}
	// A service no variable names is refused by the name it comes to
	t.Setenv("ICEBATH_TEST_WEB", "nobody")
	if done, err := choose(cfg, backends, webconfig.Backend, web.Both, "${ICEBATH_TEST_WEB}"); !done || err == nil {
		t.Fatal("a service there is none of was chosen")
	}
}
