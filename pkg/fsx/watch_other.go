//go:build !linux && !windows && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package fsx

import "errors"

// sysWatch is an empty type for systems that report no changes, so Works returns false there.
type sysWatch struct{}

func newSysWatch(*Watch) (*sysWatch, error) {
	return nil, errors.ErrUnsupported
}

func (*sysWatch) arm(map[string]*watchTarget, bool) bool {
	return false
}

func (*sysWatch) close() {}

func untoldFolder(string) bool {
	return true
}

func untoldFile(string) bool {
	return true
}
