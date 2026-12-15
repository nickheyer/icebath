package tools

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// heard counts the starts a Starter registrant hears of, by tool call ID.
type heard map[string]int

func (h heard) Tools() []tools.Def { return nil }

func (h heard) Starting(_ context.Context, call *tools.Call) { h[call.ToolCallID]++ }

// TestPatchWithArgumentsThatMakeNoEditNeverStarts runs patch calls whose arguments can make no edit through a registry: a replace
// naming a path without old_string, one without a path, a patch without content and an unknown mode. It checks that each is refused
// with its reason before anything resolves its paths, asks for approval or reports a start.
func TestPatchWithArgumentsThatMakeNoEditNeverStarts(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir).In("default")
	starts := heard{}
	registry := &tools.Registry{}
	registry.Register(starts)
	replaced := "new text"
	for _, tc := range []struct {
		name string
		call patchCall
		want string
	}{
		{"no old_string", patchCall{mode: "replace", path: "a.txt", new: &replaced}, "old_string and new_string required"},
		{"no path", patchCall{mode: "replace", new: &replaced}, "path required"},
		{"no patch", patchCall{mode: "patch"}, "patch content required"},
		{"unknown mode", patchCall{mode: "rewrite", path: "a.txt"}, "Unknown mode: rewrite"},
	} {
		def := tools.Def{Name: "patch", Starts: true, Handler: func(ctx context.Context, call *tools.Call) string {
			return (&ops{ctx: ctx, call: call, cfg: cfg}).patch(tc.call)
		}}
		out := registry.Whole(t.Context(), def, &tools.Call{Name: def.Name, ToolCallID: tc.name, SessionID: "sess-1",
			Env: &tools.Env{Config: cfg, Cwd: dir}})
		if !strings.Contains(out, tc.want) || starts[tc.name] != 0 {
			t.Fatalf("%s: result %q with %d starts heard, want %q and none", tc.name, out, starts[tc.name], tc.want)
		}
	}
}
