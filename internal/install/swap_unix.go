//go:build !windows

package install

import "os"

// Renames the staged program over the program, which processes running the old one keep reading from the file they opened
func replace(staged, program string) (string, error) {
	return "", os.Rename(staged, program)
}
