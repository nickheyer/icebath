//go:build unix

package server

import (
	"bufio"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// Account databases read to tell whether a group is an account's own private group.
const (
	passwdFile = "/etc/passwd"
	groupFile  = "/etc/group"
)

// FolderShared reports whether another account can write the folder at path, whose information is info, and so swap the control
// socket inside it. Write by others always counts. Group write counts unless the group is the owner's own private group, the user
// private group that a umask of 002 leaves on new folders: named after the owner, with no other member and no other account using it
// as its primary group. An access list on the folder can hand write to a named account whatever the group is, so group write with an
// access list counts as well. A membership that cannot be read counts as shared.
func FolderShared(path string, info fs.FileInfo) bool {
	mode := info.Mode().Perm()
	switch {
	case mode&0o002 != 0:
		return true
	case mode&0o020 == 0:
		return false
	case accessList(path):
		return true
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return !ok || !privateGroup(int(stat.Uid), int(stat.Gid))
}

// privateGroup reports whether the group gid belongs to the account uid alone: it is the account's primary group, it carries the
// account's name, it lists no other member, and no other account has it as its primary group.
func privateGroup(uid, gid int) bool {
	owner, primary, found := "", false, false
	ok := scanEntries(passwdFile, func(fields []string) bool {
		if len(fields) < 4 {
			return true
		}
		user, userErr := strconv.Atoi(fields[2])
		group, groupErr := strconv.Atoi(fields[3])
		if userErr != nil || groupErr != nil {
			return true
		}
		switch {
		case user == uid:
			owner, primary, found = fields[0], group == gid, true
		case group == gid:
			// Another account uses the group as its primary group, so the group is shared.
			primary, found = false, true
			return false
		}
		return true
	})
	if !ok || !found || !primary || owner == "" {
		return false
	}
	private := false
	ok = scanEntries(groupFile, func(fields []string) bool {
		if len(fields) < 4 {
			return true
		}
		if id, err := strconv.Atoi(fields[2]); err != nil || id != gid {
			return true
		}
		members := slices.DeleteFunc(strings.Split(fields[3], ","), func(member string) bool { return member == "" || member == owner })
		private = fields[0] == owner && len(members) == 0
		return false
	})
	return ok && private
}

// scanEntries hands each colon-separated entry of an account database to each, until each returns false. It reports whether the
// file could be read.
func scanEntries(path string, each func(fields []string) bool) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	lines := bufio.NewScanner(file)
	for lines.Scan() {
		line := strings.TrimSpace(lines.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		if !each(strings.Split(line, ":")) {
			return true
		}
	}
	return lines.Err() == nil
}
