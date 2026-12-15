//go:build !windows

package fsx

import "testing"

func TestRootedUnix(t *testing.T) {
	if !Rooted("/etc/passwd") {
		t.Error("Rooted(/etc/passwd) = false, want true")
	}
	if Rooted(`C:\x`) {
		t.Error(`Rooted(C:\x) = true, want false on Unix`)
	}
}
