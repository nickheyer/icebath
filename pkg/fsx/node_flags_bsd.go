//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package fsx

import "golang.org/x/sys/unix"

// fileFlags returns the file flags the entry carries, such as the user-immutable one.
func fileFlags(st *unix.Stat_t) uint32 { return uint32(st.Flags) }
