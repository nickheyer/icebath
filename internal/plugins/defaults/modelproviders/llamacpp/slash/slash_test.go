package slash

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// errWent marks a command that got past every check to the engine.
var errWent = errors.New("went on to the engine")

// TestWhatChangesTheDefaultModelIsKeptToTheUser verifies that /llamacpp use and add, which make a local model the default for new sessions
// or add a model provider, are refused to a sender who may not lower a protection (tools.GuardOf) before the engine is touched, and that
// the other changes, such as a download, are not held by it.
func TestWhatChangesTheDefaultModelIsKeptToTheUser(t *testing.T) {
	cfg := config.New(t.TempDir()).In("default")
	// No engine is given, so a command that gets past the checks panics on its first use of it, which counts as going on.
	c := commands{}
	run := func(ctx context.Context, line string) (err error) {
		defer func() {
			if recover() != nil {
				err = errWent
			}
		}()
		_, err = c.local(ctx, &slash.Call{Argument: line, Platform: "tui", Config: cfg})
		return err
	}
	const unproven = "icebath cannot verify that you started this client."
	guarded := tools.WithGuard(context.Background(), unproven)
	for _, line := range []string{"use vendor/model-a", "add 8080"} {
		if err := run(guarded, line); err == nil || !strings.Contains(err.Error(), unproven) {
			t.Errorf("/llamacpp %s from a guarded sender = %v, want it refused", line, err)
		}
		if err := run(context.Background(), line); !errors.Is(err, errWent) {
			t.Errorf("/llamacpp %s from an unguarded sender = %v, want it to go on to the engine", line, err)
		}
	}
	if err := run(guarded, "download vendor/model-a"); !errors.Is(err, errWent) {
		t.Errorf("/llamacpp download from a guarded sender = %v, want it to go on to the engine", err)
	}
}
