//go:build !linux

package diagnostics

// The sums of the memory mappings of the process: none kept as Linux keeps them on another system
func smapsRollup() string {
	return ""
}
