//go:build !linux

package security

// Whether the path lies on a lasting mount: the containers whose own files a program loses run Linux, and every path of this system lasts
func mounted(string) bool {
	return true
}
