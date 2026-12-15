//go:build windows

package fsx

import (
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func TestRootedWindows(t *testing.T) {
	for _, target := range []string{`C:\x`, `C:x`, `c:/x`, `\\?\C:\x`, `\??\C:\x`} {
		if !Rooted(target) {
			t.Errorf("Rooted(%q) = false, want true on Windows", target)
		}
	}
}

func TestLinkRefusedWindows(t *testing.T) {
	if !LinkRefused(windows.ERROR_PRIVILEGE_NOT_HELD) {
		t.Error("LinkRefused(ERROR_PRIVILEGE_NOT_HELD) = false, want true")
	}
	if !LinkRefused(&os.LinkError{Op: "symlink", Old: "a", New: "b", Err: windows.ERROR_PRIVILEGE_NOT_HELD}) {
		t.Error("LinkRefused(LinkError{ERROR_PRIVILEGE_NOT_HELD}) = false, want true")
	}
}
