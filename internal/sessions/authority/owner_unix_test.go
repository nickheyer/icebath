//go:build !windows

package authority

import (
	"errors"
	"os"
	"strconv"
	"testing"
)

// TestHostOwnerUnix verifies that HostOwner returns "uid:<uid>" on Unix and matches native local stamps.
func TestHostOwnerUnix(t *testing.T) {
	got, err := HostOwner()
	if uid := os.Getuid(); uid < 0 {
		if !errors.Is(err, ErrHostOwner) || got != "" {
			t.Errorf("HostOwner() = %q, %v, want ErrHostOwner", got, err)
		}
		return
	}
	if want := "uid:" + strconv.Itoa(os.Getuid()); err != nil || got != want {
		t.Fatalf("HostOwner() = %q, %v, want %q", got, err, want)
	}
	if !SameOwner("local:"+got, got, &OwnerRule{HostSubject: got}) {
		t.Error("native stamp did not match host subject")
	}
}
