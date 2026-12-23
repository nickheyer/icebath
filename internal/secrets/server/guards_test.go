package server

import (
	"maps"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/secrets/v1/secretsv1connect"
)

// TestWhatLoadsSecretsIsGuardedLikeTheSettings verifies that turning a store on, mapping or renaming a variable, reordering the stores
// and previewing a store need the capability writing the secrets settings through ConfigService.Set needs, and that reading, reloading,
// unmapping and forgetting a token do not.
func TestWhatLoadsSecretsIsGuardedLikeTheSettings(t *testing.T) {
	want := map[string]string{
		secretsv1connect.SecretServiceSwitchProcedure:  server.CanLower,
		secretsv1connect.SecretServiceBindProcedure:    server.CanLower,
		secretsv1connect.SecretServiceRenameProcedure:  server.CanLower,
		secretsv1connect.SecretServiceReorderProcedure: server.CanLower,
		secretsv1connect.SecretServicePreviewProcedure: server.CanLower,
	}
	guarded, ok := any(&service{}).(server.Guarded)
	if !ok {
		t.Fatal("SecretService guards no procedure, so a client that could not write the secrets settings can turn a store on")
	}
	if got := guarded.Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
