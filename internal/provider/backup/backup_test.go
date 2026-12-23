package backup

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// TestKeyFilesAreKeptAsSecrets verifies that backups keep the keys folder of a profile as secrets.
func TestKeyFilesAreKeptAsSecrets(t *testing.T) {
	keeps := kept{}.Keeps(nil)
	if len(keeps) != 1 || keeps[0].Path != provider.Keys || keeps[0].Kind != backup.Secret || keeps[0].Shared {
		t.Fatalf("Keeps = %+v, want the profile's keys folder as a secret", keeps)
	}
}
