//go:build !windows

package fsx

// unjoined is a no-op on non-Windows platforms because only Windows supports directory junctions.
func unjoined(path string) (string, error) {
	return path, nil
}
