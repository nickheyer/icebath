//go:build !windows && !darwin

package languages

// Non-Windows, non-macOS systems detect UI language solely from environment variables.
func system() string { return "" }

func direct() string { return "" }
