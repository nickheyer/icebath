package main

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/kernel"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// icebath is made as a process makes it, over folders of the test's own, and never started. Every feature registers into the hosts in the
// order the process registers them, so what a registry refuses by panicking, such as a section whose key leaves the tree, a setting or a
// check registered twice, fails here and not at a user's first start. Then every section the settings list for a new profile is kept as
// it says, the window is made of the screens every feature registered, so a key of theirs the keymap can't read or a place it can't add
// fails here too, and what the hosts hold is let go of with nothing failing, as a start that ends before anything opened lets go of it
func TestIcebathIsMadeWhole(t *testing.T) {
	root := t.TempDir()
	// Nothing of the user who runs the tests is read or written: their home, the folders their desktop names, the folder of their
	// icebath and the administrator's
	for name, folder := range map[string]string{"HOME": "home", "USERPROFILE": "home", "XDG_CONFIG_HOME": "home/config",
		"XDG_CACHE_HOME": "home/cache", "XDG_DATA_HOME": "home/data", "XDG_STATE_HOME": "home/state", "AppData": "home/appdata",
		"LocalAppData": "home/localappdata", profile.HomeEnv: "icebath", config.ManagedDirEnv: "managed"} {
		t.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	t.Setenv(config.ManagedSystemEnv, "")
	// The window is made for a terminal that draws no pictures, whatever terminal the tests run in, so nothing of this computer's shared
	// memory is tried or tidied
	t.Setenv("TERM", "dumb")
	ctx, end := context.WithCancel(t.Context())
	defer end()
	cfg := config.New(filepath.Join(root, "icebath"))
	made := kernel.Compose(ctx, end, cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	// The scope of a key is that of its first name, settled as a fixed section at the top registers, so a section that says it is kept
	// once for every profile and is not one of those is kept by each profile without a word
	for _, section := range cfg.Sections() {
		if section.Global && !cfg.Global(section.Key) {
			t.Errorf("section %s says it is kept once for every profile, and each profile keeps it", section.Key)
		}
	}
	// The screens as a window of this process's own server gets them, readied in the keymap as the app readies them, on no terminal
	screens := made.App.Screens(client.InProcess(made.Server.Services, nil))
	if _, err := tui.New(ctx, screens, tui.Options{}); err != nil {
		t.Errorf("no window is made of the screens the features registered: %v", err)
	}
	if err := made.App.Close(); err != nil {
		t.Errorf("the screens did not let go: %v", err)
	}
	if err := made.Stop(); err != nil {
		t.Errorf("an icebath never started did not let go: %v", err)
	}
}

// An error that says nothing, as a command that printed its own failure returns
type silent struct{}

func (silent) Error() string { return "" }

// A failure of the run is said a line for each error it holds: a server's refusal by its message alone, also beside what failed as the
// hosts let go, one with no message by its code, any other error in its own words, and an error that says nothing not at all
func TestAFailureIsSaidInItsOwnWords(t *testing.T) {
	refused := connect.NewError(connect.CodeNotFound, "No session has that id.")
	unclosed := errors.New("the store did not close")
	// What the hosts could not let go of, as the end of a run joins it to what the run ended with
	left := errors.Join(unclosed)
	for name, c := range map[string]struct {
		err  error
		want []string
	}{
		"a refusal":                 {refused, []string{"No session has that id."}},
		"a refusal and an unclosed": {errors.Join(refused, left), []string{"No session has that id.", "the store did not close"}},
		"a refusal with no message": {connect.NewError(connect.CodeUnavailable, ""), []string{"unavailable"}},
		"its own words":             {unclosed, []string{"the store did not close"}},
		"nothing":                   {silent{}, nil},
		"nothing and an unclosed":   {errors.Join(silent{}, left), []string{"the store did not close"}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := kernel.FormatErrors(c.err); !slices.Equal(got, c.want) {
				t.Errorf("said %q, not %q", got, c.want)
			}
		})
	}
}
