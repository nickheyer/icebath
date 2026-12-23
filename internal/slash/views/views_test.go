package views

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
)

// viewsSection registers the one setting the test command writes, so a write that escaped would land in a config.yaml.
type viewsSection struct{}

func (viewsSection) Sections(*config.Config) []config.Section {
	return []config.Section{{Key: "viewstest", Title: "Views test", About: "Settings the views tests write",
		Settings: []config.Setting{{Key: "viewstest.flag", Title: "Flag", About: "A setting the test command turns on.", Default: false}}}}
}

func testConfig(t *testing.T) (*config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	cfg.Register(viewsSection{})
	for _, name := range []string{"default", "work"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return cfg, dir
}

// TestOfResolvesOnlyAnExistingProfile verifies that an "@profile" prefix reaches the profile it names only when that profile exists
// under a valid name: a mistyped name and a name that leads out of the profiles folder are refused before the command reads or writes
// anything, so no folder is created for them.
func TestOfResolvesOnlyAnExistingProfile(t *testing.T) {
	cfg, dir := testConfig(t)
	var ran []string
	command := Of("probe", "[@profile] [words]", "Probe", func(_ context.Context, cfg *config.Config, _ *slash.Call, rest string) (string, error) {
		ran = append(ran, cfg.Profile()+":"+rest)
		if err := cfg.Change("viewstest.flag", true); err != nil {
			return "", err
		}
		return "ok", nil
	})

	for _, argument := range []string{"@../escape on", "@nosuch on", "@Work on", "@work/../../escape on"} {
		ran = nil
		call := &slash.Call{Argument: argument, Config: cfg}
		if said, err := command.Run(t.Context(), call); err == nil {
			t.Errorf("Run(%q) = %q, want a refusal", argument, said)
		}
		if len(ran) != 0 {
			t.Errorf("Run(%q) ran the command for %v, want it refused first", argument, ran)
		}
	}
	for _, stray := range []string{filepath.Join(dir, "escape"), cfg.ProfileDir("nosuch"), cfg.ProfileDir("Work")} {
		if _, err := os.Stat(stray); !os.IsNotExist(err) {
			t.Errorf("%s exists after a refused prefix (stat error %v)", stray, err)
		}
	}
	if found, _ := filepath.Glob(filepath.Join(dir, "**", "escape")); len(found) != 0 {
		t.Errorf("a refused prefix created %v", found)
	}

	ran = nil
	call := &slash.Call{Argument: "@work deploy", Config: cfg}
	if said, err := command.Run(t.Context(), call); err != nil || said != "ok" {
		t.Fatalf("Run(@work deploy) = (%q, %v), want (ok, nil)", said, err)
	}
	if len(ran) != 1 || ran[0] != "work:deploy" {
		t.Errorf("Run(@work deploy) ran %v, want [work:deploy]", ran)
	}
	if !cfg.In("work").GetBool("viewstest.flag") || cfg.GetBool("viewstest.flag") {
		t.Error("the setting was not written to the named profile alone")
	}
	if call.UiAction == nil || call.UiAction.Target != "probe" || call.UiAction.Argument != "@work deploy" {
		t.Errorf("Run(@work deploy) UiAction = %+v, want the view on the whole argument", call.UiAction)
	}

	// Without a prefix the command runs for the caller's own profile.
	ran = nil
	if _, err := command.Run(t.Context(), &slash.Call{Argument: "plain words", Config: cfg}); err != nil {
		t.Fatal(err)
	}
	if len(ran) != 1 || ran[0] != "default:plain words" {
		t.Errorf("Run(plain words) ran %v, want [default:plain words]", ran)
	}
}

// TestProfileRefusesWhatOfRefuses verifies the exported resolver the commands with their own "@profile" handling call.
func TestProfileRefusesWhatOfRefuses(t *testing.T) {
	cfg, _ := testConfig(t)
	for _, named := range []string{"../escape", "nosuch", "Work"} {
		if got, err := Profile(t.Context(), cfg, named); err == nil {
			t.Errorf("Profile(%q) = %v, want a refusal", named, got.Profile())
		}
	}
	got, err := Profile(t.Context(), cfg, "work")
	if err != nil || got.Profile() != "work" {
		t.Fatalf("Profile(work) = (%v, %v), want the work profile", got, err)
	}
}
