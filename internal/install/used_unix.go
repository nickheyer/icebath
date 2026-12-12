//go:build !windows

package install

import (
	"os"
	"os/user"
	"strconv"
)

// runsAsMe reports whether a systemd unit's last User= names the current account; a unit naming none runs as root.
func runsAsMe(unit string) bool {
	account := "root"
	if found := unitUser.FindAllStringSubmatch(unit, -1); len(found) > 0 {
		account = found[len(found)-1][1]
	}
	uid, err := strconv.Atoi(account)
	if err != nil {
		named, err := user.Lookup(account)
		if err != nil {
			return false
		}
		if uid, err = strconv.Atoi(named.Uid); err != nil {
			return false
		}
	}
	return uid == os.Getuid()
}

// platformServiceHomes returns nil on Unix, where serviceHomes scans unit files directly.
func platformServiceHomes(string, []string) []string {
	return nil
}
