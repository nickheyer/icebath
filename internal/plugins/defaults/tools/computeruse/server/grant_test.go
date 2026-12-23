package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	cuconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/drivers"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	computerusev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1"
)

// TestGrantSentAgainAnswersAsTheFirst verifies that ComputerUseService.Grant sent again with the request ID of an earlier request gets
// that request's answer without asking again, also after the profile selected another driver, and that another request ID, or none,
// asks again and answers for the driver selected now.
func TestGrantSentAgainAnswersAsTheFirst(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	tm := terminal.New(cfg, hooks.New(cfg))
	pk := packages.New(cfg)
	ex := extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, pk, &sessions.Registry{})
	driver := cua.New(tm, pk, nil)
	catalog := drivers.Register(&ex.Registry, driver)
	cfg.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools"}})
	cuconfig.Register(cfg, catalog.Options)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ex.Close()
		tm.Close()
		cfg.Close()
	})
	// A catalog address nothing answers keeps the profile's extensions offline.
	if err := cfg.Set(extensionsconfig.CatalogURL, "https://127.0.0.1:1/catalog.json"); err != nil {
		t.Fatal(err)
	}
	svc := &service{config: cfg, verbs: NewVerbs(driver, catalog)}
	grant := func(id string) (*computerusev1.DriverPermissions, error) {
		return svc.Grant(context.Background(), &computerusev1.GrantRequest{RequestId: id})
	}
	// No request reaches the built-in driver, which would ask the system: every one names a driver no extension provides, and the
	// answer says which, so an answer kept from the first request is told from one made for the driver selected since.
	if err := cfg.Set(cuconfig.Backend, "remote-desk"); err != nil {
		t.Fatal(err)
	}
	first, err := grant("request-a")
	if err != nil || first.GetDriver() != "remote-desk" || first.GetProblem() == "" {
		t.Fatalf("the first grant = %v, %v, want the answer for the driver remote-desk", first, err)
	}
	if err := cfg.Set(cuconfig.Backend, "other-desk"); err != nil {
		t.Fatal(err)
	}
	again, err := grant("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("the grant sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
	}
	for _, id := range []string{"request-b", ""} {
		other, err := grant(id)
		if err != nil || other.GetDriver() != "other-desk" || other.GetProblem() == "" {
			t.Errorf("the grant with request ID %q = %v, %v, want it asked again for the driver selected now", id, other, err)
		}
	}
}
