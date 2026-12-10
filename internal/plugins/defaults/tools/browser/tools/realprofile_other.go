//go:build !windows

package tools

// shellProgID is unused on non-Windows hosts.
func shellProgID(string) string { return "" }

// registryProgID is unused on non-Windows hosts.
func registryProgID() string { return "" }
