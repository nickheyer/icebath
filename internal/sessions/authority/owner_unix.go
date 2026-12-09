//go:build !windows

package authority

import (
	"os"
	"strconv"
)

// HostOwner returns the operating system subject for the user that runs this process, the HostSubject of an OwnerRule: uid: and the
// real user id in decimal. A system that gives a process no numeric user id returns ErrHostOwner.
func HostOwner() (string, error) {
	uid := os.Getuid()
	if uid < 0 {
		return "", ErrHostOwner
	}
	return "uid:" + strconv.Itoa(uid), nil
}
