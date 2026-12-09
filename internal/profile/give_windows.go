//go:build windows

package profile

import (
	"errors"

	"github.com/nickheyer/icebath/v2/internal/launch"
)

// Windows gives files to accounts rather than ids, so the home names no owner there and nothing is given
func give(string, int, int, *launch.Startup) (int, string, error) {
	return 0, "", errors.New("Windows gives files to accounts rather than ids, so nothing is given away.")
}

// Owner and group ids of the path, which Windows files have none of
func ownerIDs(string) (int, int, bool) {
	return 0, 0, false
}
