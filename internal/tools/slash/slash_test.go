package slash

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// shelf registers two tools in two toolsets, a toolset holding both, and the command line's place, which starts from the web toolset.
type shelf struct{}

func (shelf) Tools() []tools.Def {
	run := func(context.Context, *tools.Call) string { return "" }
	return []tools.Def{{Name: "web_search", Toolset: "web", Schema: tools.Schema("Searches the web", nil, nil), Handler: run},
		{Name: "read_file", Toolset: "file", Schema: tools.Schema("Reads a file", nil, nil), Handler: run}}
}

func (shelf) Toolsets() []tools.Toolset {
	return []tools.Toolset{{Name: "core", Members: []string{"web", "file"}}}
}

func (shelf) Bundles() []tools.Bundle {
	return []tools.Bundle{{Title: "Every other place", Toolset: "core"}, {Surface: "cli", Title: "Command line", Toolset: "web"}}
}

// TestASenderWhoMayNotLowerAProtectionTurnsNoToolOn verifies that every /tools change that can turn a tool on (enable, and a place's
// enable, base and reset) is refused to a sender who may not lower a protection (tools.GuardOf), in any letter case, and leaves the
// settings as they were, while turning tools off is refused to nobody and the person at an icebath window turns them on.
func TestASenderWhoMayNotLowerAProtectionTurnsNoToolOn(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	base := config.New(dir)
	host := tools.New(base, hooks.New(base))
	if err := base.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { base.Close() })
	host.Register(shelf{})
	cfg := base.In("default")
	f := filler{tools: host}
	ctx := context.Background()
	run := func(ctx context.Context, argument string) (string, error) {
		return f.run(ctx, &slash.Call{Platform: "tui", Config: cfg, Argument: argument})
	}
	if said, err := run(ctx, "disable web"); err != nil {
		t.Fatalf("/tools disable web at an icebath window = %q, %v", said, err)
	}
	if said, err := run(ctx, "place cli disable file"); err != nil {
		t.Fatalf("/tools place cli disable file at an icebath window = %q, %v", said, err)
	}
	disabled, places := cfg.GetStringSlice(toolsconfig.Disabled), cfg.Get(toolsconfig.Places)
	if !slices.Contains(disabled, "web_search") {
		t.Fatalf("tools.disabled after /tools disable web = %v, want web_search in it", disabled)
	}
	const why = "This session answers everyone in this chat, so a protection cannot be turned off for all of them from here."
	guarded := tools.WithGuard(tools.WithAuthor(ctx, tools.Author{ID: "user-a", Name: "User A"}), why)
	for _, argument := range []string{"enable web", "ENABLE web_search", "place cli enable file", "place cli ENABLE file",
		"place cli base core", "place cli reset", "place CLI Reset"} {
		said, err := run(guarded, argument)
		if err == nil || err.Error() != why {
			t.Errorf("/tools %s from a sender who may not lower a protection = %q, %v, want it refused with the guard", argument, said, err)
		}
		if got := cfg.GetStringSlice(toolsconfig.Disabled); !slices.Equal(got, disabled) {
			t.Fatalf("/tools %s from a sender who may not lower a protection changed tools.disabled to %v", argument, got)
		}
		if got := cfg.Get(toolsconfig.Places); !reflect.DeepEqual(got, places) {
			t.Fatalf("/tools %s from a sender who may not lower a protection changed the places to %v", argument, got)
		}
	}
	for _, argument := range []string{"disable file", "place cli disable web"} {
		if said, err := run(guarded, argument); err != nil || !strings.Contains(said, "off") {
			t.Errorf("/tools %s from a sender who may not lower a protection = %q, %v, want the tools turned off", argument, said, err)
		}
	}
	if said, err := run(ctx, "enable web"); err != nil {
		t.Fatalf("/tools enable web at an icebath window = %q, %v", said, err)
	}
	if got := cfg.GetStringSlice(toolsconfig.Disabled); slices.Contains(got, "web_search") {
		t.Fatalf("tools.disabled after /tools enable web at an icebath window = %v, want web_search out of it", got)
	}
	if said, err := run(ctx, "place cli reset"); err != nil {
		t.Fatalf("/tools place cli reset at an icebath window = %q, %v", said, err)
	}
	if got := cfg.Get(toolsconfig.Places); got != nil {
		if entry, ok := got.(map[string]any)["cli"]; ok {
			t.Fatalf("the command line's place after /tools place cli reset at an icebath window = %v, want its defaults", entry)
		}
	}
}
