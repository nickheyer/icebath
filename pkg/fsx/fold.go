package fsx

import (
	"runtime"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// Path as two paths are compared on this system: case folded in full on windows and darwin, whose file systems ignore case by default, and
// on darwin also composed, as APFS reads a name in any Unicode normal form as the same name, and as it is elsewhere
func Fold(path string) string {
	switch runtime.GOOS {
	case "windows":
		return cases.Fold().String(path)
	case "darwin":
		return norm.NFC.String(cases.Fold().String(norm.NFC.String(path)))
	}
	return path
}
