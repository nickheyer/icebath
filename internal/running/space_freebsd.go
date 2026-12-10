//go:build freebsd

package running

import (
	"strconv"

	"golang.org/x/sys/unix"
)

// pidSpace returns the FreeBSD jail ID so PIDs from separate jails are not compared directly.
func pidSpace() string {
	jail, err := unix.SysctlUint32("security.jail.jid")
	if err != nil {
		return ""
	}
	return "jail:" + strconv.FormatUint(uint64(jail), 10)
}
