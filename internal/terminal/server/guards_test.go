package server

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
)

// TestChoosingWhereCommandsRunIsGuardedLikeItsSetting verifies that switching the command environment needs the same capability as
// writing its setting through ConfigService.Set, and that only that procedure is guarded.
func TestChoosingWhereCommandsRunIsGuardedLikeItsSetting(t *testing.T) {
	guards := (&service{}).Guards()
	if guards[terminalv1connect.BackendServiceUseProcedure] != server.CanLower {
		t.Fatalf("Guards()[%s] = %q, want %q", terminalv1connect.BackendServiceUseProcedure,
			guards[terminalv1connect.BackendServiceUseProcedure], server.CanLower)
	}
	if len(guards) != 1 {
		t.Fatalf("Guards() = %v, want BackendService.Use alone", guards)
	}
}
