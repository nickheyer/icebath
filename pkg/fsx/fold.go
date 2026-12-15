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

// FoldAll normalizes text for a comparison that must not depend on case on any platform: full case folding and NFC normalization, so a
// name differs from another only when no case-insensitive or normalizing volume could store them as one.
func FoldAll(text string) string {
	return norm.NFC.String(cases.Fold().String(norm.NFC.String(text)))
}
