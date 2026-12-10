package fsx

import (
	"runtime"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// Fold normalizes path for filesystem comparison: full case folding on Windows and macOS, plus NFC normalization on macOS.
func Fold(path string) string {
	switch runtime.GOOS {
	case "windows":
		return cases.Fold().String(path)
	case "darwin":
		return norm.NFC.String(cases.Fold().String(norm.NFC.String(path)))
	}
	return path
}
