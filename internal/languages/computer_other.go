//go:build !windows && !darwin

package languages

// systems returns nothing on systems other than Windows and macOS. There the user's languages come from the environment alone.
func systems() []string { return nil }

func direct() string { return "" }
