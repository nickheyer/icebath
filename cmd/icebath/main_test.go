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

// TestIcebathIsMadeWhole verifies that the program's server composes in an isolated folder without starting, so a duplicate or invalid
// registration fails here first, that every registered settings section keeps its declared scope, and that a server that never started
// stops cleanly.
func TestIcebathIsMadeWhole(t *testing.T) {
	root := t.TempDir()
	// Isolate all user, XDG, and managed directories inside the temp dir.
	for name, folder := range map[string]string{"HOME": "home", "USERPROFILE": "home", "XDG_CONFIG_HOME": "home/config",
		"XDG_CACHE_HOME": "home/cache", "XDG_DATA_HOME": "home/data", "XDG_STATE_HOME": "home/state", "AppData": "home/appdata",
		"LocalAppData": "home/localappdata", profile.HomeEnv: "icebath", config.ManagedDirEnv: "managed"} {
		t.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	t.Setenv(config.ManagedSystemEnv, "")
	ctx, end := context.WithCancel(t.Context())
	defer end()
	cfg := config.New(filepath.Join(root, "icebath"))
	made := kernel.Compose(ctx, end, cfg)
	// The composed program stops however the test ends, before its context ends, and a program that never started stops cleanly.
	defer func() {
		if err := made.Stop(); err != nil {
			t.Errorf("stopping unstarted kernel failed: %v", err)
		}
	}()
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	// A config key takes its scope from its top-level section, so a global section that config.Global does not name is a mistake.
	for _, section := range cfg.Sections() {
		if section.Global && !cfg.Global(section.Key) {
			t.Errorf("section %s is marked global but resolves per profile", section.Key)
		}
	}
}

// silent is an error with an empty message, such as one whose words were already written where the person reads them.
type silent struct{}

func (silent) Error() string { return "" }

// TestAFailureIsSaidInItsOwnWords verifies that FormatErrors writes one line per error, takes a Connect error's message, or its code
// when the message is empty, and leaves an empty error out.
func TestAFailureIsSaidInItsOwnWords(t *testing.T) {
	refused := connect.NewError(connect.CodeNotFound, "No session has that id.")
	unclosed := errors.New("the store did not close")
	// Simulate a close error joined to the run error.
	left := errors.Join(unclosed)
	for name, c := range map[string]struct {
		err  error
		want []string
	}{
		"connect error":            {refused, []string{"No session has that id."}},
		"connect and close errors": {errors.Join(refused, left), []string{"No session has that id.", "the store did not close"}},
		"empty connect error":      {connect.NewError(connect.CodeUnavailable, ""), []string{"unavailable"}},
		"plain error":              {unclosed, []string{"the store did not close"}},
		"empty error":              {silent{}, nil},
		"empty and close errors":   {errors.Join(silent{}, left), []string{"the store did not close"}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := kernel.FormatErrors(c.err); !slices.Equal(got, c.want) {
				t.Errorf("FormatErrors() = %q, want %q", got, c.want)
			}
		})
	}
}
