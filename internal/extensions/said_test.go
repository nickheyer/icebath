package extensions

import (
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the extensions say of their settings, the catalog's address and the limits they wait for, is said as the settings write it, ${NAME}
// and all, while what they use reads the variable
func TestSettingsAreSaidAsWritten(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: extensionsconfig.Key, Title: "Extensions", Settings: []config.Setting{
		{Key: extensionsconfig.CatalogURL, Title: "Catalog", Default: ""},
		{Key: extensionsconfig.LoadLimit, Title: "Start limit", Default: 10 * time.Second},
		{Key: extensionsconfig.DownloadLimit, Title: "Download limit", Default: time.Minute},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_CATALOG", "https://catalog.example.com/index.json")
	t.Setenv("ICEBATH_TEST_LIMIT", "45s")
	for key, value := range map[string]any{extensionsconfig.CatalogURL: "${ICEBATH_TEST_CATALOG}",
		extensionsconfig.LoadLimit: "${ICEBATH_TEST_LIMIT}"} {
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if cfg.GetString(extensionsconfig.CatalogURL) != "https://catalog.example.com/index.json" ||
		cfg.GetDuration(extensionsconfig.LoadLimit) != 45*time.Second {
		t.Fatal("the settings are not read for use")
	}
	if got := settingText(cfg, extensionsconfig.CatalogURL); got != "${ICEBATH_TEST_CATALOG}" {
		t.Fatalf("the catalog is shown as %q", got)
	}
	if got := limitText(cfg, extensionsconfig.LoadLimit); got != "${ICEBATH_TEST_LIMIT}" {
		t.Fatalf("the start limit is shown as %q", got)
	}
	if got := limitText(cfg, extensionsconfig.DownloadLimit); got != strs.Span(time.Minute) {
		t.Fatalf("the download limit is shown as %q", got)
	}
}
