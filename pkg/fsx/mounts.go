package fsx

import (
	"strconv"
	"strings"
)

// Kinds of file system, as the system names them, that a folder shared with a virtual machine is on: virtiofs and 9p as Docker Desktop,
// OrbStack, Podman and WSL mount a folder of the host in a Linux guest, virtiofs as a macOS guest mounts one, and p9fs as a FreeBSD guest
// mounts one. Their shared memory differs on the two sides of the machine, so a write-ahead log there damages a database without warning
var VMKinds = []string{"virtiofs", "fuse.virtiofs", "9p", "9p2000", "9p2000.l", "9p2000.u", "p9fs"}

// Kinds of network file system, as the system names them, where each lock of a write-ahead log is a trip to the server that can hold a
// database up for many seconds: those Linux names, smbfs, afpfs and webdav as macOS and the BSDs name theirs, sshfs as FreeBSD names it,
// and RemoteKind, which Windows gives every network share. A generic FUSE file system is not among them, since it can be local
var NetworkKinds = []string{"nfs", "nfs4", "cifs", "smb", "smb2", "smb3", "sshfs", "fuse.sshfs", "smbfs", "afpfs", "webdav", "fusefs.sshfs",
	RemoteKind}

// Kind of file system of a folder on a network share of Windows: the system tells a drive is on the network and names the file system the
// server keeps, such as NTFS, rather than how the share is reached
const RemoteKind = "remote"

// MountKind returns the kind of file system that the folder is on, in lower case, with every link in the path followed as far as the path
// is there, so a folder that is a link into a shared mount is on the kind of that mount. Linux and Android read the longest mount point
// holding the folder in the mount table of this process, /proc/self/mountinfo, as upstream does. macOS and the BSDs ask the system for the
// kind of the nearest folder on the path that is there, and Windows asks for the file system of the folder's volume, which is RemoteKind
// for a network share. Every other system, and a folder none of these can answer for, gives an empty kind
func MountKind(folder string) string {
	return mountKind(Resolved(folder))
}

// MountKindIn returns the kind of file system of the longest mount point in the mount table that holds the folder, in lower case, and empty
// when no mount point holds it. A line of the table names its mount point in the fifth field and its kind in the first field after a lone
// dash. Of two mounts on one mount point the later one lies on top, so it is the one the folder is on
func MountKindIn(table, folder string) string {
	best, kind := -1, ""
	for line := range strings.Lines(table) {
		head, tail, ok := strings.Cut(line, " - ")
		fields, after := strings.Fields(head), strings.Fields(tail)
		if !ok || len(fields) < 5 || len(after) == 0 {
			continue
		}
		if mount := unescaped(fields[4]); len(mount) >= best && Within(folder, mount) {
			best, kind = len(mount), strings.ToLower(after[0])
		}
	}
	return kind
}

// unescaped returns a field of the mount table with its escapes undone: the table writes a space, tab, line break or backslash as a
// backslash and three octal digits
func unescaped(field string) string {
	var out strings.Builder
	for i := 0; i < len(field); i++ {
		if field[i] == '\\' && i+3 < len(field) {
			if n, err := strconv.ParseUint(field[i+1:i+4], 8, 8); err == nil {
				out.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		out.WriteByte(field[i])
	}
	return out.String()
}
