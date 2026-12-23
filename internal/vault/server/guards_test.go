package server

import (
	"maps"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/vault/v1/vaultv1connect"
)

// TestVaultSettingWritesAreGuardedLikeTheSettings verifies that turning a password manager source on or off and moving the vault key
// need the capability writing those settings through ConfigService.Set needs, and that no other vault procedure is guarded.
func TestVaultSettingWritesAreGuardedLikeTheSettings(t *testing.T) {
	want := map[string]string{
		vaultv1connect.VaultServiceSetSourceProcedure: server.CanLower,
		vaultv1connect.VaultServiceMoveKeyProcedure:   server.CanLower,
	}
	guarded, ok := any(&service{}).(server.Guarded)
	if !ok {
		t.Fatal("VaultService guards no procedure, so a client that could not write the vault settings can turn a source on")
	}
	if got := guarded.Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
