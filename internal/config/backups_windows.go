//go:build windows

package config

// Whether the folder at the path, or the nearest folder above it that exists, belongs to another account than the one icebath runs as:
// on Windows what an account may write is a matter of the folder's access list, which a refused write shows, and a file has no user id
// to compare, so never
func foreign(string) bool {
	return false
}
