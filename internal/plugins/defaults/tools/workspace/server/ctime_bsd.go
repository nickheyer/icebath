//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package server

import "syscall"

// changed returns a file's status change time in nanoseconds.
func changed(stat *syscall.Stat_t) int64 { return stat.Ctimespec.Nano() }
