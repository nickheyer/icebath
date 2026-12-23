//go:build windows

package profile

import (
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/launch"
)

// give is unsupported on Windows because ownership is account-based rather than numeric UID/GID.
func give(string, int, int, *launch.Startup) (int, string, error) {
	return 0, "", errors.New("Windows uses account-based ownership rather than numeric UIDs/GIDs.")
}

// ownerIDs returns false on Windows where numeric UID/GID ownership does not exist.
func ownerIDs(string) (int, int, bool) {
	return 0, 0, false
}
