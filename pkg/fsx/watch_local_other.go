//go:build netbsd || openbsd || dragonfly

package fsx

// untoldFolder returns true on these BSDs because local filesystem detection is not implemented, forcing callers to poll.
func untoldFolder(string) bool {
	return true
}

// untoldFile returns false because untoldFolder already marks all paths on these platforms as requiring polling.
func untoldFile(string) bool {
	return false
}
