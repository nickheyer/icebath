//go:build !windows && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package fsx

import "golang.org/x/sys/unix"

// fileFlags returns 0 on platforms that do not expose per-file stat flags.
func fileFlags(*unix.Stat_t) uint32 { return 0 }
