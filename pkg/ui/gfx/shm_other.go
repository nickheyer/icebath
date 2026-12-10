//go:build !linux

package gfx

import "errors"

// errNoShm is returned on platforms without /dev/shm support.
var errNoShm = errors.New("shared memory is only supported on linux")

func shmPut(name string, data []byte) error { return errNoShm }

func shmLink(from, to string) error { return errNoShm }

func shmRemove(name string) {}

func shmWorks() bool { return false }

func shmSweep(prefix string) {}

func shmReap() {}
