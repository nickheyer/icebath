package server

import (
	"maps"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/hooks/v1/hooksv1connect"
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
	for _, read := range []string{hooksv1connect.HooksServiceWatchProcedure, hooksv1connect.HooksServiceMatchProcedure} {
		if _, held := guarded.Guards()[read]; held {
			t.Errorf("Guards() guards %s, which only reads", read)
		}
	}
}

// TestAnAgentProcessReadsTheHooksAndNothingElse verifies that the procedures an agent process may call are the ones that only read:
// listing, watching and checking a tool matcher.
func TestAnAgentProcessReadsTheHooksAndNothingElse(t *testing.T) {
	readable, ok := any(&service{}).(server.Readable)
	if !ok {
		t.Fatal("HooksService declares no procedure an agent process may read")
	}
	want := []string{hooksv1connect.HooksServiceListProcedure, hooksv1connect.HooksServiceWatchProcedure,
		hooksv1connect.HooksServiceMatchProcedure}
	if got := readable.Reads(); !slices.Equal(got, want) {
		t.Fatalf("Reads() = %v, want %v", got, want)
	}
}
