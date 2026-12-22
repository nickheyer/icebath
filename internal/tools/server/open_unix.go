//go:build !windows

package server

import (
	"os"
	"syscall"
)

// readFlags opens a saved file for reading without blocking, so a FIFO put in its place never holds the stream open.
const readFlags = os.O_RDONLY | syscall.O_NONBLOCK
