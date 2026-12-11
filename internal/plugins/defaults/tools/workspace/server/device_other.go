//go:build !windows

package server

// device returns "" where every path names an ordinary file system entry: device names and data streams are Windows rules.
func device(string) string { return "" }
