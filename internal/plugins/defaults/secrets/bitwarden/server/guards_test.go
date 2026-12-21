package server

import (
	"maps"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/bitwarden/v1/bitwardenv1connect"
)

// TestBitwardenSetupAndTokensAreGuardedLikeTheSettings verifies that setting Bitwarden up and saving its access token need the capability
// writing those settings through ConfigService needs, and that reading its state, listing projects and validating do not.
func TestBitwardenSetupAndTokensAreGuardedLikeTheSettings(t *testing.T) {
	want := map[string]string{
		bitwardenv1connect.BitwardenServiceSetupProcedure:     server.CanLower,
		bitwardenv1connect.BitwardenServiceSaveTokenProcedure: server.CanLower,
		bitwardenv1connect.BitwardenServiceTokenProcedure:     server.CanLower,
	}
	guarded, ok := any(&service{}).(server.Guarded)
	if !ok {
		t.Fatal("BitwardenService guards no procedure, so a client that could not write the Bitwarden settings can set it up")
	}
	if got := guarded.Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
