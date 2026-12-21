package slash

import (
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/surface"
)

// A detail level for one session is kept by the client, so /detail <level> --session asks the calling client to keep it. The
// terminal app declares ClientFeatures, and it is given the action, never the refusal meant for a client that keeps no such level.
func TestADetailLevelForOneSessionGoesToTheClientThatDeclaresIt(t *testing.T) {
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	run := func(features []string) (*slash.Call, string, error) {
		call := &slash.Call{SessionID: "s1", Argument: "detailed --session", Platform: surface.TUI, Config: cfg,
			Client: surface.Client{Surface: surface.TUI, Kind: surface.TUI, Features: features}}
		said, err := displayCommands{}.detail(t.Context(), call)
		return call, said, err
	}
	call, said, err := run(ClientFeatures())
	if err != nil {
		t.Fatalf("/detail detailed --session from the terminal app failed: %v", err)
	}
	action := call.UiAction
	if action == nil || action.Kind != slash.UiActionClientAction || action.Target != "detail" || action.Argument != "detailed --session" {
		t.Fatalf("/detail detailed --session asked for %+v, want the client action detail with argument %q", action, "detailed --session")
	}
	// A client action has no text: the client keeps the level and says so, and nothing about its view goes to the session.
	if said != "" {
		t.Errorf("/detail detailed --session answered %q beside the client action, want no text", said)
	}
	if !slices.Contains(ClientFeatures(), slash.ActionFeature("detail")) {
		t.Error("ClientFeatures does not declare the detail client action")
	}
	// A client that keeps no detail level of its own is told so and asked for nothing.
	call, _, err = run(nil)
	if err == nil || call.UiAction != nil {
		t.Fatalf("/detail detailed --session from a client without the detail action = (%+v, %v), want a refusal", call.UiAction, err)
	}
}
