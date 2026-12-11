package tools

import "golang.org/x/sys/windows"

// commandWords splits a command line the way Windows programs split theirs, with double quotes grouping words and backslashes kept.
func commandWords(text string) ([]string, error) {
	return windows.DecomposeCommandLine(text)
}
