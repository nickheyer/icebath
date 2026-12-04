//go:build !windows && !darwin

package languages

// Systems other than Windows and macOS name the user's language in the environment alone
func system() string { return "" }

func direct() string { return "" }
