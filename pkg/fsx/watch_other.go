//go:build !linux && !windows && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package fsx

import "errors"

// sysWatch is a stub for platforms without native filesystem change notifications.
type sysWatch struct{}

func newSysWatch(*Watch) (*sysWatch, error) {
	return nil, errors.ErrUnsupported
}

func (*sysWatch) arm(map[string]*watchTarget, bool) bool {
	return false
}

func (*sysWatch) close() {}

func (*sysWatch) wait() {}

func untoldFolder(string) bool {
	return true
}

func untoldFile(string) bool {
	return true
}
