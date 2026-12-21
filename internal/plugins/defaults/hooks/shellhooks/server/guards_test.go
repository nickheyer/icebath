package server

import (
	"maps"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/hooks/v1/hooksv1connect"
)

// TestWhatLetsAHookRunIsGuardedLikeItsSetting verifies that every hooks procedure that adds, edits, approves, turns on or runs a hook or
// webhook whether or not it is approved needs the capability writing the hook settings through ConfigService.Set needs, and that listing,
// removing, revoking and checking, which runs only the hooks already approved, do not.
func TestWhatLetsAHookRunIsGuardedLikeItsSetting(t *testing.T) {
	want := map[string]string{}
	for _, procedure := range []string{
		hooksv1connect.HooksServiceAddProcedure,
		hooksv1connect.HooksServiceEditProcedure,
		hooksv1connect.HooksServiceAllowProcedure,
		hooksv1connect.HooksServiceAcceptProcedure,
		hooksv1connect.HooksServiceTestProcedure,
		hooksv1connect.HooksServiceAddWebhookProcedure,
		hooksv1connect.HooksServiceEditWebhookProcedure,
		hooksv1connect.HooksServiceAllowFolderProcedure,
		hooksv1connect.HooksServiceSwitchFolderProcedure,
		hooksv1connect.HooksServiceTestFolderProcedure,
	} {
		want[procedure] = server.CanLower
	}
	guarded, ok := any(&service{}).(server.Guarded)
	if !ok {
		t.Fatal("HooksService guards no procedure, so a client that could not write the hook settings can add, approve and run a hook")
	}
	if got := guarded.Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
