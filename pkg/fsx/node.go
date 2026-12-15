package fsx

import "io/fs"

// Node holds metadata read from a directory entry without following a final link, including type,
// permissions, size, timestamps, hard-link count, and file identity.
type Node struct {
	Mode fs.FileMode
	Size int64
	// Content mtime (Written) and metadata/content ctime (Changed) in nanoseconds since epoch (Changed is 0 if unsupported).
	Written, Changed int64
	// True when no program can set Changed back short of changing the clock, as on Unix, where the kernel stamps it on every change
	Fixed bool
	// Hard links to the entry, 0 when unknown
	Links uint64
	// Device and inode (or Windows volume serial and file index), with Inode 0 when unknown.
	Device, Inode uint64
	// Platform file flags (such as BSD/macOS user-immutable flags), or 0 when unsupported.
	Flags uint32
}

// Same reports whether n and other are one file by identity.
func (n Node) Same(other Node) bool {
	return n.Inode != 0 && n.Device == other.Device && n.Inode == other.Inode
}
