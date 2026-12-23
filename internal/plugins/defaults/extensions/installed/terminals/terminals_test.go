package terminals

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Verify an extension terminal that declares one folder for profile files gives every profile that folder, trimmed, and the withheld
// folder (Home) is the same one.
func TestEveryProfileOfAnExtensionTerminalKeepsTheDeclaredFolder(t *testing.T) {
	here := config.New(filepath.Join(t.TempDir(), "here"))
	t.Cleanup(func() { here.Close() })
	at := site{extension: "boxes", key: "boxes", from: "Boxes"}
	backend := (&places{}).shaped(at, &protocolv1.TerminalBackend{Name: "boxes", Remote: true, Home: " ~/.icebath "}, "boxes")
	if backend.Home != "~/.icebath" || backend.HomeFor != nil {
		t.Fatalf("declared folder %q with HomeFor set %v, want ~/.icebath without it", backend.Home, backend.HomeFor != nil)
	}
	for _, profile := range []string{"default", "work"} {
		if got := backend.ProfileHome(here.In(profile)); got != "~/.icebath" {
			t.Errorf("%s keeps its files in %q, want ~/.icebath", profile, got)
		}
	}
}

// Verify an extension terminal that asks for a folder of each profile's own gives each profile of each computer its own folder inside the
// declared one, none inside another, while the declared folder stays the one withheld.
func TestEachProfileOfAPerProfileExtensionTerminalKeepsItsOwnFolder(t *testing.T) {
	here, there := config.New(filepath.Join(t.TempDir(), "here")), config.New(filepath.Join(t.TempDir(), "there"))
	t.Cleanup(func() {
		here.Close()
		there.Close()
	})
	at := site{extension: "boxes", key: "boxes", from: "Boxes"}
	backend := (&places{}).shaped(at, &protocolv1.TerminalBackend{Name: "boxes", Remote: true, Home: " ~/.icebath-boxes/ ", PerProfile: true},
		"boxes")
	if backend.Home != "~/.icebath-boxes/" || backend.HomeFor == nil {
		t.Fatalf("declared folder %q with HomeFor set %v, want ~/.icebath-boxes/ with it", backend.Home, backend.HomeFor != nil)
	}
	folders := map[string]string{}
	for who, cfg := range map[string]*config.Config{"default": here.In("default"), "work": here.In("work"),
		"default elsewhere": there.In("default")} {
		folder := backend.ProfileHome(cfg)
		if folder != terminal.ProfileFolder("~/.icebath-boxes", cfg) || !strings.HasPrefix(folder, "~/.icebath-boxes/") ||
			strings.Contains(strings.TrimPrefix(folder, "~/.icebath-boxes/"), "/") {
			t.Errorf("%s keeps its files in %q, want a folder of its own directly inside ~/.icebath-boxes", who, folder)
		}
		if again := backend.ProfileHome(cfg); again != folder {
			t.Errorf("%s keeps its files in %q and then in %q", who, folder, again)
		}
		folders[who] = folder
	}
	for a, first := range folders {
		for b, second := range folders {
			if a != b && (first == second || strings.HasPrefix(second, first+"/")) {
				t.Errorf("%s keeps its files at %q, which holds the files of %s at %q", a, first, b, second)
			}
		}
	}
}
