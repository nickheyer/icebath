//go:build !windows

package authority

import (
	"os"
	"strconv"
)

// HostOwner returns the OS user subject ("uid:<uid>") for OwnerRule.HostSubject, or ErrHostOwner if no numeric UID is available.
func HostOwner() (string, error) {
	uid := os.Getuid()
	if uid < 0 {
		return "", ErrHostOwner
	}
	return "uid:" + strconv.Itoa(uid), nil
}
