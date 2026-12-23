package server

import (
	"maps"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/onepassword/v1/onepasswordv1connect"
)

// TestOnePasswordSetupAndTokensAreGuardedLikeTheSettings verifies that setting 1Password up and saving its service account token need
// the capability writing those settings through ConfigService needs, and that reading its state and accounts do not.
func TestOnePasswordSetupAndTokensAreGuardedLikeTheSettings(t *testing.T) {
	want := map[string]string{
		onepasswordv1connect.OnePasswordServiceSetupProcedure: server.CanLower,
		onepasswordv1connect.OnePasswordServiceTokenProcedure: server.CanLower,
	}
	guarded, ok := any(&service{}).(server.Guarded)
	if !ok {
		t.Fatal("OnePasswordService guards no procedure, so a client that could not write the 1Password settings can set it up")
	}
	if got := guarded.Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
