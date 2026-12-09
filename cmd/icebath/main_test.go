package main

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/kernel"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

// The test composes icebath headless the way the process does, over its own temporary folders, and never starts it. Every headless
// feature registers into the hosts in the process's order, so a registry that panics on a bad registration fails here and not at a
// user's first start: a section with a key outside the tree, or a setting or a check registered twice. Every section the settings list
// for a new profile then keeps the scope it declares, and the hosts close without an error, the way a start that ends early closes them.
// The window built from the registered screens is tested in internal/kernel/app
func TestIcebathIsMadeWhole(t *testing.T) {
	root := t.TempDir()
	// The test reads and writes nothing that belongs to the user who runs it: not their home, their desktop folders, their icebath
	// folder or the administrator's folder
	for name, folder := range map[string]string{"HOME": "home", "USERPROFILE": "home", "XDG_CONFIG_HOME": "home/config",
		"XDG_CACHE_HOME": "home/cache", "XDG_DATA_HOME": "home/data", "XDG_STATE_HOME": "home/state", "AppData": "home/appdata",
		"LocalAppData": "home/localappdata", profile.HomeEnv: "icebath", config.ManagedDirEnv: "managed"} {
		t.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	t.Setenv(config.ManagedSystemEnv, "")
	ctx, end := context.WithCancel(t.Context())
	defer end()
	cfg := config.New(filepath.Join(root, "icebath"))
	made := kernel.ComposeHeadless(ctx, end, cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	// A key's scope comes from its first name, which a fixed top section settles when it registers. A section that claims the
	// every-profile scope without being such a section would be kept per profile without any warning
	for _, section := range cfg.Sections() {
		if section.Global && !cfg.Global(section.Key) {
			t.Errorf("section %s says it is kept once for every profile, and each profile keeps it", section.Key)
		}
	}
	if err := made.Stop(); err != nil {
		t.Errorf("an icebath that never started did not close cleanly: %v", err)
	}
}

// An error with an empty text, the kind a command returns after it printed its own failure
type silent struct{}

func (silent) Error() string { return "" }

// A failed run prints one line for each error inside it. A server's refusal prints only its message, also when it is joined with a close
// failure. A refusal with no message prints its code, any other error prints its own text, and an error with an empty text prints nothing
func TestAFailureIsSaidInItsOwnWords(t *testing.T) {
	refused := connect.NewError(connect.CodeNotFound, "No session has that id.")
	unclosed := errors.New("the store did not close")
	// A close failure, joined the way the end of a run joins it to the run's own error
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
