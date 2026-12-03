//go:build netbsd || openbsd || dragonfly

package fsx

// untoldFolder returns true, because this code does not ask these systems whether a file system is local.
// A watch on them therefore never counts as working, and every caller keeps its own timer.
func untoldFolder(string) bool {
	return true
}

// untoldFile returns false, because untoldFolder already answers for every path.
func untoldFile(string) bool {
	return false
}
