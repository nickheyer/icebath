//go:build !windows

package fsx

import (
	"strings"
	"testing"
)

func TestForeignLockErrorUnix(t *testing.T) {
	stale := (&ForeignLockError{Path: "/p/x.lock"}).Error()
	if !strings.Contains(stale, "sudo rm /p/x.lock") {
		t.Fatalf("stale ForeignLockError = %q, want sudo rm command", stale)
	}
	held := (&ForeignLockError{Path: "/p/x.lock", Held: true}).Error()
	if !strings.Contains(held, "sudo lsof /p/x.lock") {
		t.Fatalf("held ForeignLockError = %q, want sudo lsof command", held)
	}
}
