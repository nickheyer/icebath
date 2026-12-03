//go:build freebsd

package running

import (
	"strconv"

	"golang.org/x/sys/unix"
)

// What the pids this process sees are of: its jail as the system numbers it, as a jail sees its own processes alone, so a pid asked
// about from another tells nothing
func pidSpace() string {
	jail, err := unix.SysctlUint32("security.jail.jid")
	if err != nil {
		return ""
	}
	return "jail:" + strconv.FormatUint(uint64(jail), 10)
}
