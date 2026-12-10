package fsx

import (
	"strconv"
	"strings"
)

// VMKinds lists filesystem types used by VM host-shared folders (Docker Desktop, OrbStack, Podman, WSL, macOS, FreeBSD),
// where mismatched host/guest shared memory corrupts SQLite WAL databases.
var VMKinds = []string{"virtiofs", "fuse.virtiofs", "9p", "9p2000", "9p2000.l", "9p2000.u", "p9fs"}

// NetworkKinds lists network filesystem types where SQLite WAL locking incurs remote round-trips (excluding generic FUSE, which may be local).
var NetworkKinds = []string{"nfs", "nfs4", "cifs", "smb", "smb2", "smb3", "sshfs", "fuse.sshfs", "smbfs", "afpfs", "webdav", "fusefs.sshfs",
	RemoteKind}

// RemoteKind is the synthetic filesystem kind returned for Windows network drives reporting a local type such as NTFS.
const RemoteKind = "remote"

// MountKind returns the lowercase filesystem type hosting folder after resolving symlinks along existing path prefixes, or empty if unknown.
func MountKind(folder string) string {
	return mountKind(Resolved(folder))
}

// MountKindIn returns the lowercase filesystem type of the longest matching mount point for folder in a /proc/self/mountinfo table.
// For stacked mounts at the same path, the later entry takes precedence.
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

// unescaped decodes octal escape sequences (\040, \011, \012, \134) in a mountinfo path field.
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
