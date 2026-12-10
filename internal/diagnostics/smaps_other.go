//go:build !linux

package diagnostics

// smapsRollup is unsupported outside Linux and returns "".
func smapsRollup() string {
	return ""
}
