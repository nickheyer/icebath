//go:build !windows

package authority

import (
	"errors"
	"os"
	"strconv"
	"testing"
)

// TestHostOwnerUnix checks that the host subject on unix is uid: and the real user id of the process, and that a stamp of a native
// grant for that subject is the owner's under a rule built from it.
func TestHostOwnerUnix(t *testing.T) {
	got, err := HostOwner()
	if uid := os.Getuid(); uid < 0 {
		if !errors.Is(err, ErrHostOwner) || got != "" {
			t.Errorf("HostOwner() = %q, %v, want ErrHostOwner for a process without a user id", got, err)
		}
		return
	}
	if want := "uid:" + strconv.Itoa(os.Getuid()); err != nil || got != want {
		t.Fatalf("HostOwner() = %q, %v, want %q", got, err, want)
	}
	if !SameOwner("local:"+got, got, &OwnerRule{HostSubject: got}) {
		t.Error("the native stamp of the host subject is not the owner's")
	}
}
